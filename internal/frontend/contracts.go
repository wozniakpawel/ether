// Package frontend defines the protocol-facing contracts provided by Ether.
package frontend

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// Protocol identifies a surface independently of client product or platform.
type Protocol = core.Protocol

// PlaybackClientID scopes a client installation to its frontend protocol.
// Playback and support captures use the same key to correlate one device.
func PlaybackClientID(protocol Protocol, deviceID string) string {
	return fmt.Sprintf("%d:%s%s", len(protocol), protocol, deviceID)
}

// ProtocolHTTP is the release protocol for a stream URL read with HTTP
// range requests. Its value stays owned by core.
const ProtocolHTTP = core.ProtocolHTTP

// Placement identifies where rows are rendered.
type Placement string

const (
	PlacementHome    Placement = "home"
	PlacementLibrary Placement = "library"
	PlacementDetail  Placement = "detail"
)

// RowPurpose describes why a row exists, independent of wire-level hub IDs.
type RowPurpose = core.RowPurpose

const (
	RowContinue         RowPurpose = "continue"
	RowNextUp           RowPurpose = "nextUp"
	RowRecentlyReleased RowPurpose = "recentlyReleased"
	RowRecentlyAdded    RowPurpose = "recentlyAdded"
	RowCollection       RowPurpose = "collection"
	RowRecommendation   RowPurpose = "recommendation"
	RowLive             RowPurpose = "live"
	RowWatchlist        RowPurpose = "watchlist"
	RowRecentContexts   RowPurpose = core.PurposeRecentContexts
	RowEvents           RowPurpose = core.PurposeEvents
	RowLiked            RowPurpose = core.PurposeLiked
)

type View struct {
	// Revision changes when the published library definition changes.
	Revision string
	ID       string
	Name     string
	Type     core.MediaType
	// Virtual is true only when the host asserts this library has no physical
	// locations. False means the host did not assert virtual origin.
	Virtual bool
	// LibraryID is the stable integer identity in the libraries store.
	LibraryID core.LibraryID
	// GeneratedCatalogue identifies a seeded Movies or TV Shows catalogue.
	GeneratedCatalogue bool `json:"-"`
	// KindKey and PluginID are set for plugin-provided libraries (empty for
	// built-in and filter libraries).
	KindKey  string
	PluginID string
	// Native is the protocol-native presentation string on the bound protocol
	// (for example, MediaBrowser CollectionType or Plex base type).
	Native string
	// Subset is true when the library narrows a broader canonical catalogue
	// with rules, visibility defaults, narrower sources, or a collection.
	Subset bool
	// Plugin library presentation metadata (optional; populated for plugin libraries).
	Media       core.MediaClass      `json:"media,omitempty"`
	Card        string               `json:"card,omitempty"`
	DateDisplay string               `json:"dateDisplay,omitempty"`
	Experience  string               `json:"experience,omitempty"` // watch|listen|read|gallery|live… (core.LibraryExperience*)
	Tabs        []ViewTab            `json:"tabs,omitempty"`
	Sorts       []string             `json:"sorts,omitempty"`
	SortLabels  map[string]string    `json:"sortLabels,omitempty"`
	Facets      []ViewFacet          `json:"facets,omitempty"`
	KindLevels  []core.KindLevelView `json:"kindLevels,omitempty"`
	ListLevels  []string             `json:"-"`
	// TabsCustomized distinguishes owner tab lists from protocol defaults.
	TabsCustomized bool `json:"-"`
	// HiddenBrowseTabs retain the query settings for direct links to hidden grids.
	HiddenBrowseTabs []ViewTab `json:"-"`
}

// EffectiveExperience is the library experience apps should present the view
// with: the declared one, else its media class default (listen for music).
func (v View) EffectiveExperience() string {
	return core.EffectiveLibraryExperience(v.Experience, v.Media)
}

// LibraryExperiences lists the experiences Ether assigns (plugins may name others).
var LibraryExperiences = core.LibraryExperiences

// ViewTab describes one sub-tab of a library view.
type ViewTab struct {
	ID                string          `json:"id"`
	Label             string          `json:"label"`
	Kind              string          `json:"kind"`
	Level             string          `json:"level,omitempty"`
	Facet             string          `json:"facet,omitempty"`
	Order             string          `json:"order,omitempty"`
	Sort              string          `json:"sort,omitempty"`
	Direction         string          `json:"direction,omitempty"`
	Card              string          `json:"card,omitempty"`
	Layout            string          `json:"layout,omitempty"`
	Search            bool            `json:"search,omitempty"`
	SearchPlaceholder string          `json:"searchPlaceholder,omitempty"`
	Filters           *core.TabFilter `json:"filters,omitempty"`
}

// LibraryLiveRequest asks a plugin library's live tab for currently live items.
type LibraryLiveRequest struct {
	Tab    string
	Query  string
	Filter string
	Cursor string
	Limit  int
}

// LibraryLiveItem is one live stream item returned by a plugin library live tab.
// ThumbRef is an opaque Ether image reference (LibraryLiveThumbPrefix + hash),
// never a raw upstream URL.
type LibraryLiveItem struct {
	ID       string
	Title    string
	Subtitle string
	Badge    string
	Viewers  *int
	Tags     []string
	ThumbRef string
	Live     bool
}

// LibraryLiveFilter is one optional filter chip returned with a live tab page.
type LibraryLiveFilter struct {
	Key   string
	Label string
}

// LibraryLivePage is one page of live items from a plugin library live tab.
type LibraryLivePage struct {
	Items      []LibraryLiveItem
	Filters    []LibraryLiveFilter
	NextCursor string
}

// LibraryLiveStream is the server-side resolved direct stream for one live item.
type LibraryLiveStream struct {
	URL     string
	Headers map[string]string
	MIME    string
	Title   string
}

// LibraryLive lists and resolves live streams for plugin libraries that declare
// a "live" tab. Nil means plugin library live tabs are not wired.
type LibraryLive interface {
	ListLive(ctx context.Context, viewer *core.Viewer, viewID string, req LibraryLiveRequest) (LibraryLivePage, error)
	ResolveLive(ctx context.Context, viewer *core.Viewer, viewID string, tab string, itemID string) (LibraryLiveStream, error)
}

// LibraryScopeReader exposes a library view's browse-scope filter and indexed
// membership check for frontends that query the catalogue directly for built-in
// sections or filter search/hub results inside one library view.
type LibraryScopeReader interface {
	LibraryBrowseFilter(ctx context.Context, viewer *core.Viewer, viewID string, req core.Filter) (core.Filter, bool, error)
	LibraryMembers(ctx context.Context, libraryID core.LibraryID, keys []core.RatingKey) (map[core.RatingKey]bool, bool, error)
}

// OwnedChildrenReader returns the children (seasons for a show, episodes for a
// season or recursive show) owned by a local-folder or Arr library when the
// request carries an owned scope or the viewer only reaches the show through
// owned libraries. When handled is false, callers use the normal catalogue path.
type OwnedChildrenReader interface {
	OwnedChildren(ctx context.Context, viewer *core.Viewer, parent *core.Title, recursive bool) ([]core.Title, bool, error)
}

// DirectLiveTarget identifies an ephemeral direct-URL live stream tuned through
// the session broker without registering a Live TV channel.
type DirectLiveTarget struct {
	LibraryID core.LibraryID
	Tab       string
	ItemID    string
	Title     string
	URL       string
	Headers   map[string]string
	MIME      string
}

// ViewFacet describes one plugin-declared filter facet on a library view.
type ViewFacet struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Type  string `json:"type"`
	Multi bool   `json:"multi"`
}

// FacetBucket is one discrete filter bucket for a plugin library facet.
type FacetBucket struct {
	ID              string `json:"id"`
	Label           string `json:"label"`
	Count           int    `json:"count"`
	CountLowerBound bool   `json:"countLowerBound,omitempty"`
}

// FacetCollection is one facet-backed collection entry with its newest item.
type FacetCollection struct {
	NetworkArtwork  core.NetworkCardArtwork `json:"-"`
	ID              string                  `json:"id"`
	Name            string                  `json:"name"`
	ItemCount       int                     `json:"itemCount"`
	NewestItem      *core.Title             `json:"-"`
	CountLowerBound bool                    `json:"countLowerBound,omitempty"`
}

// FacetCollectionPage is one page of facet-backed collections.
type FacetCollectionPage struct {
	Items      []FacetCollection
	More       bool
	Incomplete bool
}

// LibraryFacetBuckets is an optional Experience capability returning discrete
// filter buckets for a plugin library's declared facet field.
type LibraryFacetBuckets interface {
	LibraryFacetBuckets(ctx context.Context, viewer *core.Viewer, device core.Device, viewID, field string) ([]FacetBucket, error)
}

// LibraryJumpCounter is an optional Experience capability counting a
// library's titles per first-character bucket of the title order ('#',
// 'A' to 'Z', '~') from maintained indexes alone. ok is false when the
// counts cannot come from them without reading the library.
// LibraryJumpScope reports, without reading the library, whether the
// viewer's view of it is one the counts can cover; a listing starting at a
// bucket is served for exactly those views.
type LibraryJumpCounter interface {
	LibraryJumpCounts(ctx context.Context, viewer *core.Viewer, viewID string) (counts []core.FacetValue, ok bool, err error)
	LibraryJumpScope(ctx context.Context, viewer *core.Viewer, viewID string) (ok bool, err error)
}

// WithLibraryJumpRead keeps a jump count or listing on bounded local indexes.
func WithLibraryJumpRead(ctx context.Context) context.Context {
	return core.WithSearchLocalOnly(core.WithTallyOnlyFacetReads(ctx))
}

// LibraryFacetBucketsAtLevel is an optional Experience capability returning
// discrete filter buckets scoped to a specific plugin hierarchy level.
type LibraryFacetBucketsAtLevel interface {
	LibraryFacetBucketsAtLevel(ctx context.Context, viewer *core.Viewer, device core.Device, viewID, level, field string) ([]FacetBucket, error)
}

// LevelFacetReader is an optional Experience capability returning facet values
// scoped to a specific plugin hierarchy level or protocol item type.
type LevelFacetReader interface {
	FacetsAtLevel(ctx context.Context, viewer *core.Viewer, device core.Device, viewID, level, name string) ([]core.FacetValue, error)
}

// LibraryFacetCollections is an optional Experience capability returning a
// single page of facet-backed collections ordered by count (default) or name.
type LibraryFacetCollections interface {
	LibraryFacetCollections(ctx context.Context, viewer *core.Viewer, device core.Device, viewID, field, order string, page PageQuery) (FacetCollectionPage, error)
}

// OwnedCollectionMatcher lets search select titles before loading collection members.
type OwnedCollectionMatcher interface {
	ListOwnedMatching(context.Context, *User, MediaType, string, func(string) bool) ([]Collection, error)
}

// CollectionPager is an optional Collections capability returning one page
// of a library type's collections plus the total, without listing them all.
type CollectionPager interface {
	ListPage(ctx context.Context, user *User, typ MediaType, offset, limit int) ([]Collection, int, error)
}

// AdjustedCollectionPager applies visibility and count adjustments while paging
// collections so the offset and total reflect the adjusted results.
type AdjustedCollectionPager interface {
	ListPageAdjusted(ctx context.Context, user *User, typ MediaType, offset, limit int, adjust func([]Collection) []Collection) ([]Collection, int, error)
}

// ShelfAuthorizationRevisionSource supplies the shared policy revision needed
// to authorize shelf continuations independently of the shelf's content.
type ShelfAuthorizationRevisionSource interface {
	ShelfAuthorizationRevision(context.Context) (int64, error)
}

type pluginLibraryOpenKey struct{}

// WithPluginLibraryOpen marks a client visit to a specific library page.
func WithPluginLibraryOpen(ctx context.Context) context.Context {
	return context.WithValue(ctx, pluginLibraryOpenKey{}, true)
}

func IsPluginLibraryOpen(ctx context.Context) bool {
	return ctx.Value(pluginLibraryOpenKey{}) == true
}

// PluginLibraryRowsReader is an optional Experience capability returning a
// plugin library's rows tab (Recommendations page "library:<id>/<tab>";
// tab "" is the library's first rows tab), arranged by that page.
type PluginLibraryRowsReader interface {
	PluginLibraryRows(ctx context.Context, viewer *core.Viewer, device core.Device, viewID, tab string) (PluginShelfRows, error)
}

// PluginLibraryRetainedRowsReader serves a bounded catalogue prefix while a
// protocol starts the ordinary library rows build separately.
type PluginLibraryRetainedRowsReader interface {
	PluginLibraryRetainedRows(ctx context.Context, viewer *core.Viewer, device core.Device, viewID, tab string) (PluginShelfRows, error)
}

// PluginShelfRows carries scan completeness even if layout omitted an
// incomplete or empty row.
type PluginShelfRows struct {
	Rows          []Row
	ScanTruncated bool
	// Pending means deferred catalogue work can change these rows.
	Pending bool
	// Retained means the current policy admitted saved candidates while pending.
	Retained bool
}

// RowEntryKind identifies a neutral entry independently of wire formats.
type RowEntryKind string

const (
	RowEntryTitle       RowEntryKind = "title"
	RowEntryCollection  RowEntryKind = "collection"
	RowEntryPlaylist    RowEntryKind = "playlist"
	RowEntryLiveChannel RowEntryKind = "liveChannel"
	RowEntryDirectory   RowEntryKind = "directory"
)

// RowEntry is a tagged union: Kind identifies the one non-nil payload.
// Handle is an opaque, server-issued interaction capability scoped to the
// viewer and device; it is not an account credential.
type RowEntry struct {
	Watchlist   bool
	Badge       string
	Kind        RowEntryKind
	Handle      string
	Title       *core.Title
	Collection  *core.Collection
	Playlist    *core.Playlist
	LiveChannel *RowLiveChannel
	Directory   *RowDirectory
}

// RowLiveChannel contains viewer-visible channel metadata, never source URLs.
type RowLiveChannel struct {
	ID, Number, Name, Logo string
	GuideReference         string
	Current, Next          *RowProgramme
	Images                 []Image
}

// RowProgramme describes one guide entry without an upstream stream URL.
type RowProgramme struct {
	ID, Title, EpisodeTitle string
	Rating                  string
	Summary                 string // guide synopsis
	Start, End              time.Time
	Season, Episode         int
	Item                    core.RatingKey
	Images                  []Image
}

// RowDirectory identifies a browsable destination in the experience.
type RowDirectory struct {
	ID, Title, Description, Image string
	Kind                          string
}

// RowLayout describes Home Designer presentation selected by experience.
type RowLayout struct {
	RankedTop10    bool
	PreviewOnFocus bool
	// PreviewOnFocusPolicy retains the owner override when a shelf becomes a hero.
	PreviewOnFocusPolicy *bool
	Order                int
	Style                string
	// StylePolicy is the owner's row style (RowStyleStandard, RowStyleHero,
	// RowStyleWide), "" when the owner left the app's default.
	StylePolicy string
	// HideWatched drops the viewer's fully watched titles from the row.
	HideWatched bool
	Paint       RowPaint
	Always      bool
	// Present is the page row's presentation (Recommendations): layout,
	// card, role, personal, library, experience, surface. Wire adapters
	// copy it; unknown values draw as a standard shelf.
	Present RowPresentation
}

// RowPaint carries optional presentation colors and artwork references.
type RowPaint struct {
	Background, Foreground, Accent string
	Artwork                        string
}

type Row struct {
	TitleMessage     *rowtext.Message `json:"-"`
	LayoutItemLimit  int              // Entries can include alternatives until layout completes.
	CollectionEdited bool
	RankedTop10      bool
	PreviewOnFocus   bool
	// Situation is the server-owned ranking context retained for deferred receipts.
	Situation core.HomeSituation
	ID, Title string
	// Key is the row's identity across visits when ID is a per-visit
	// snapshot id; "" means ID is already stable.
	Key          string
	Purpose      RowPurpose
	Kind         string // Stable semantic producer kind, independent of protocol.
	Layout       RowLayout
	Style        string
	Promoted     bool
	Rank         int
	ImpressionID string
	// Handle is a server-issued row interaction capability.
	Handle string
	// Entries is the ordered heterogeneous row; Items remains for compatibility.
	Entries []RowEntry
	Items   []core.Title
	More    bool
	// ScanTruncated reports that the viewer-filter scan could not fill this row.
	ScanTruncated bool
	Collection    core.RatingKey
}
type RowRequest struct {
	// HomeFallbackOnly requests a bounded, indexed hero fill through the normal
	// policy, owner layout and receipt pipeline. It is internal to Home.
	HomeFallbackOnly bool
	ExcludeItems     []core.RatingKey
	Viewer           *core.Viewer
	Device           core.Device
	Placement        Placement
	ViewID           string
	// Tab is a library's rows tab (page "library:<id>/<tab>"); "" is the
	// library's first rows tab.
	Tab   string
	Item  core.RatingKey
	Limit int
	// Purpose asks for one row. The zero value still returns the whole placement.
	Purpose RowPurpose
}

// RowInteractionKind is a viewer action on an issued row or entry.
type RowInteractionKind string

const (
	RowImpression RowInteractionKind = "impression"
	RowClick      RowInteractionKind = "click"
	RowPlay       RowInteractionKind = "play"
)

type RowInteraction struct {
	Viewer   *core.Viewer
	Device   core.Device
	Protocol Protocol
	Handle   string
	Kind     RowInteractionKind
}

// RowInteractionReporter validates issued handles, membership and device scope
// before recording actions. Clients must never construct handles or contexts.
type RowInteractionReporter interface {
	ReportRowInteraction(context.Context, RowInteraction) error
}

// FavoriteKind namespaces stable, policy-checked entity identifiers.
type FavoriteKind string

const (
	FavoriteTitle      FavoriteKind = "title"
	FavoritePerson     FavoriteKind = "person"
	FavoriteCollection FavoriteKind = "collection"
	FavoriteChannel    FavoriteKind = "channel"
	FavoriteEntity     FavoriteKind = "entity"
)

// FavoriteRef identifies an entity in its own namespace.
type FavoriteRef struct {
	Kind FavoriteKind
	ID   string
}

type ItemRequest struct {
	Viewer *core.Viewer
	Device core.Device
	Key    core.RatingKey
	// IncludeClientYouTube opts into YouTube trailers that can play on the device.
	IncludeClientYouTube bool
	// IntroOnly requests the authorized feature without detail enrichment.
	IntroOnly bool
	// ExtrasOnly requests the authorized title and its extras without playback or artwork enrichment.
	ExtrasOnly bool
	// MarkersOnly requests the authorized title and its playback markers.
	MarkersOnly bool
	// VersionsOnly refreshes the authorized title's version menu after a
	// release search completes during an open detail request.
	VersionsOnly bool
	// VersionCaps carries the host's device and viewer limits for an opened
	// item's version menu, including a refresh during the same request.
	VersionCaps *core.ClientCaps
}

// DateFilter is the date predicate accepted by the shared catalogue boundary.
type DateFilter = core.DateFilter

// ProviderID is one external provider identifier requested by a client
// (for example Jellyfin/Emby AnyProviderIdEquals=tmdb.872585).
type ProviderID struct {
	Provider string // lowercased provider name: "tmdb", "imdb", "tvdb", ...
	ID       string // trimmed provider-specific id value
}

// AllowsPluginTypeName checks whether a projected type name is meaningful for
// the title's declared media in the requesting protocol.
func (q ItemQuery) AllowsPluginTypeName(name string, class core.MediaClass) bool {
	if q.MediaBrowserTypes && class != core.MediaClassVideo {
		switch name {
		case "movie", "show", "series", "season", "episode":
			return false
		}
	}
	return true
}

// MatchesItemTypes evaluates the include and exclude predicates on a title.
func (q ItemQuery) MatchesItemTypes(t Title) bool {
	if q.MediaBrowserTypes && t.Key.IsLocalPersonalKey() && t.MBItemType != "" {
		for _, excluded := range q.ExcludedTypes {
			if strings.EqualFold(string(excluded), t.MBItemType) {
				return false
			}
		}
		if len(q.Types) == 0 && len(q.UnservedTypes) == 0 {
			return true
		}
		for _, want := range q.Types {
			if strings.EqualFold(string(want), t.MBItemType) {
				return true
			}
		}
		for _, kind := range q.UnservedTypes {
			if strings.EqualFold(kind, t.MBItemType) {
				return true
			}
		}
		return false
	}
	allows := func(name string) bool {
		return !t.Key.IsPluginKey() || q.AllowsPluginTypeName(name, t.MediaClass)
	}
	matchesClip := func(name string) bool {
		return !q.MediaBrowserTypes && name == "clip" && t.Key.IsPluginKey() &&
			t.Type == core.TypeMovie && t.MediaClass == core.MediaClassVideo
	}
	if slices.Contains(q.ExcludedTypes, t.Type) && allows(string(t.Type)) {
		return false
	}
	for _, excluded := range q.ExcludedTypes {
		if matchesClip(string(excluded)) ||
			t.MBItemType != "" && MatchesPluginMBType(string(excluded), t.MBItemType) && allows(string(excluded)) {
			return false
		}
	}
	if len(q.Types) == 0 && len(q.UnservedTypes) == 0 {
		return true
	}
	if slices.Contains(q.Types, t.Type) && allows(string(t.Type)) {
		return true
	}
	// Plugin levels can also match Plex role names and declared MediaBrowser types.
	for _, want := range q.Types {
		name := string(want)
		if allows(name) && (matchesClip(name) || t.MediaRole != "" && strings.EqualFold(name, string(t.MediaRole)) ||
			t.MBItemType != "" && MatchesPluginMBType(name, t.MBItemType)) {
			return true
		}
	}
	for _, kind := range q.UnservedTypes {
		if allows(kind) && (strings.EqualFold(kind, string(t.Type)) || MatchesPluginMBType(kind, t.MBItemType)) {
			return true
		}
	}
	return false
}

// MatchesPluginMBType keeps existing Video filters working for plugin levels
// now published as MusicVideo.
func MatchesPluginMBType(requested, projected string) bool {
	return strings.EqualFold(requested, projected) ||
		projected == "MusicVideo" && strings.EqualFold(requested, "Video")
}

type ItemQuery struct {
	// SeekOnly requires an indexed boundary for a deep ordinal page.
	SeekOnly bool `json:"-"`
	// SplitAudioChapters exposes declared time ranges as playable child items.
	SplitAudioChapters bool
	// IndexedOnly refuses catalogue-wide fallback walks.
	IndexedOnly bool
	// After continues an indexed listing past its previous page boundary.
	After core.RatingKey
	// AdjacentTo selects the anchor and its immediately neighboring visible items.
	AdjacentTo core.RatingKey
	// StartAt selects an inclusive starting item after authorization, filtering
	// and ordering. Offset and Limit apply to the resulting suffix. It cannot
	// be combined with AdjacentTo; an absent or filtered anchor is not found.
	StartAt core.RatingKey
	// PersonalRankSort applies the stored personal comparator used by
	// secondary sorts. The experience chooses it for supported filters.
	PersonalRankSort bool
	Offset, Limit    int
	// CountOnly asks a root catalogue reader to skip ranking and hydration.
	CountOnly bool
	Sort      core.SortOrder
	// SeriesTitleSort uses the parent series title when sorting episodes by title.
	SeriesTitleSort bool
	// EpisodeTitleTieBreak applies SortName after SeriesSortName.
	EpisodeTitleTieBreak bool
	Desc                 bool
	Types                []core.MediaType
	// MediaBrowserTypes restricts video item types to plugin levels that declare video.
	MediaBrowserTypes bool
	// UnservedTypes names the client's requested item kinds (Jellyfin/Emby
	// IncludeItemTypes, lowercased) that do not map to a core.MediaType. Empty
	// Types with a non-empty UnservedTypes means the client named only kinds
	// the catalogue cannot hold: the request must answer empty, not list every
	// type (Moonfin's Favorites screen asks for Person and the music kinds,
	// #405). A plugin library whose presentation declares the kind still
	// serves it; callers consult configured libraries before answering empty.
	UnservedTypes []string
	// ExcludedTypes contains core media type names excluded by the client.
	ExcludedTypes []core.MediaType
	// CatalogueOnly limits a search to the catalogue's own media classes
	// (Types): a client whose search filter offers each plugin library kind
	// separately (Vela's Movies and Shows) asked for films or series, not for
	// books, music or other plugin items that borrow that card shape.
	CatalogueOnly bool
	// SearchView and SearchSupplements apply to the Vela type-ahead read.
	SearchView        string
	SearchSupplements bool
	// Level selects a specific declared hierarchy level key on a plugin library.
	Level string
	// Role selects children matching a semantic role (or role-less level key) on a plugin library.
	Role                string
	Recursive           bool
	Season              *int // Optional presented season number.
	RegularEpisodesOnly bool // Exclude episodes in the presented Specials season.
	// NoPlaceholders leaves out the episodes that are only announced or wait for a copy.
	NoPlaceholders      bool
	CollectionKey       core.RatingKey
	CollectionSortTerms []core.BrowseSortTerm
	Filter              core.Filter
	// PluginTitleFilter applies MediaBrowser title fields independently of plugin facet declarations.
	PluginTitleFilter *core.Filter
	Watched           *bool
	Resumable         bool
	Favorite          *bool
	// ProviderIDs holds external provider identifiers to match (OR semantics:
	// an item matches if it carries any listed provider id). When
	// FilterByProviderIDs is true, only matching items are returned; an empty
	// or unknown-provider list returns an empty page (Total 0) rather than
	// dropping the filter.
	ProviderIDs         []ProviderID
	FilterByProviderIDs bool
	// NoTotal is for clients that page without a total. A library page
	// answered from the catalogue's indexes then skips counting the matches,
	// which reads every title the filter admits; Page.Total is Offset plus
	// the items returned. Other pages still report their exact total.
	NoTotal bool
	// CheapTotal, when paired with NoTotal, populates Page.Total and sets
	// Page.TotalExact only when an exact count is available cheaply (tallies,
	// cached counts, or bounded index counts); otherwise Page.TotalExact stays
	// false and no full-library count runs.
	CheapTotal bool
	// SuppressExpand disables on-demand background plugin facet/person expansion
	// for internal shelf probes and search fan-out.
	SuppressExpand bool
	// ChildScanLimit bounds work for a stored plugin subtree probe. If the
	// subtree cannot be read within this window, the probe returns no items.
	ChildScanLimit int
	// CandidateScanLimit bounds the rows read by the fallback for a flat
	// catalogue page when policy cannot be applied by the indexed path.
	CandidateScanLimit int
	// PluginViewerHistoryOnly drives a recent shelf from this viewer's
	// recorded activity, including undated progress and ancestor rollups.
	PluginViewerHistoryOnly bool
	// PluginScanLimit bounds the candidate window when viewer policy requires
	// filtering a plugin library outside SQL.
	PluginScanLimit int
}

// Continuation distinguishes a known next page from exhaustion and a
// truncated source that cannot determine whether more matches exist.
type Continuation string

const (
	ContinuationMore      Continuation = "more"
	ContinuationExhausted Continuation = "exhausted"
	ContinuationUnknown   Continuation = "unknown"
)

// SearchRank is an authorized match in the bounded search order.
type SearchRank struct {
	Key        core.RatingKey
	ExactTitle bool
}

type SearchPage struct {
	// Rank lists the bounded matches in order, before the page is hydrated.
	// Page.Total counts this window. TotalExact is true when the source also
	// establishes the count for the entire query.
	Rank []SearchRank
	// ExactTitlePrefix supplies the length of the leading exact-title group
	// when the source returns only the selected page and its total.
	ExactTitlePrefix *int `json:"-"`
	Descriptive      *DescriptiveSearchStatus
	Page             core.Page
	TotalExact       bool
	Continuation     Continuation
	// Pending reports that a slower source (a plugin's remote catalogue) was
	// still answering: the page holds what Ether already had, and the same
	// search shortly returns more. Only searches run with
	// core.WithSearchPending answer early.
	Pending bool
}

// Image identifies an image authorized for an item. Path is an opaque,
// server-owned source reference: callers must neither interpret it as a URL nor
// construct one themselves. Tag changes when the selected artwork changes.
// Older adapters may still return a TMDB path while migrating to opaque refs.
type Image struct {
	Kind, Path, Tag string
	// Subject identifies an entity within the authorized item, such as the
	// tmdb:<id> person whose credit owns a portrait. It is part of the grant.
	Subject string
	// Width and Height describe the cached source pixels; zero means unknown.
	Width, Height int
	// BlurHash is a cached preview of the source; empty means unavailable.
	BlurHash string
	// ThumbHash is padded base64 of the cached source's standard ThumbHash;
	// empty means the background computation has not completed.
	ThumbHash string
	// WideVersion, on a backdrop, is the version of the owner's design of the
	// title's wide card. WideCardArtwork carries it to the image request.
	WideVersion string
	// ArtVersion, on a backdrop, names the pictures the title's wide card may be
	// drawn from that arrive after it is first listed.
	ArtVersion string
}

// SameImage compares stable authorization identity, excluding optional metadata.
func SameImage(a, b Image) bool {
	return a.Kind == b.Kind && a.Path == b.Path && a.Tag == b.Tag && a.Subject == b.Subject
}

const (
	ImagePoster   = "poster"
	ImageBackdrop = "backdrop"
	ImageLogo     = "logo"
	ImageThumb    = "thumb"
	ImageBanner   = "banner"
	ImageStill    = "still"
	ImagePerson   = "person"
	ImageChannel  = "channel"
)

type Version struct {
	ID string
	// ReleaseID is the concrete release described by this row, even when ID
	// names a version slot.
	ReleaseID string `json:"-"`
	// Name is a viewer-facing description of the version’s media facts.
	Name string
	// Display carries picker facts separately from probed file metadata.
	Display VersionDisplay `json:"-"`
	// Edition is the release's named cut when the catalogue recorded one.
	Edition string
	// MenuEdition identifies a cut shown in a multi-edition picker.
	MenuEdition string `json:"-"`
	// AddedAt follows date added. Movies and episodes use their own release
	// or air date. Series and seasons use the latest aired episode, then
	// the premiere. It is not a catalogue insertion, observation, or refresh.
	AddedAt              time.Time
	Media                core.MediaInfo
	PreferredAudioStream *int `json:"-"`
	// Markers are ranges for this version's probed timeline. Nil means the
	// version has no separate timeline yet; a detail-level marker set is not
	// a substitute when several files are present.
	Markers []Marker
	// Source facts are absent unless they are known for this version. FileName
	// is a basename only; DateModified is never a catalogue fallback date.
	FileName     string     `json:"fileName,omitempty"`
	PartCount    *int       `json:"partCount,omitempty"`
	ETag         string     `json:"etag,omitempty"`
	DateModified *time.Time `json:"dateModified,omitempty"`
	PublishedAt  *time.Time `json:"publishedAt,omitempty"`
}

// VersionDisplay describes a named source before or after it is probed.
type VersionDisplay struct {
	ReleaseInfo  core.ReleaseInfo
	Availability core.VersionAvailability
	FileLabel    string
	Label        string
	ReleaseName  string
	Height       int
	AudioCodec   string
	HDR          bool
	Size         int64
}

type Marker struct {
	Type       string
	Start, End time.Duration
}

// SessionMarkers describes only a complete set bound to the current source.
// Known=false means the source has not established a complete marker set.
type SessionMarkers struct {
	Known      bool
	SourceETag string
	Markers    []Marker
}

// ExtraStreams resolves a playable trailer or clip the extras service registered.
// Open returns a direct media URL. Callers authorize the parent before Open.
type ExtraStreams interface {
	Lookup(core.RatingKey) (Extra, bool)
	Open(context.Context, core.RatingKey) (container, rawURL string, headers map[string]string, err error)
	Enabled() bool
	List(ctx context.Context, parent *core.Title, lang string) ([]ExtraClip, error)
	Clip(key core.RatingKey) (ExtraClip, bool)
	Resolve(ctx context.Context, e ExtraClip) (ResolvedExtra, error)
	PrewarmBytes() int64
}

// KindMedia is an opened byte-addressable stream for a plugin kind item.
type KindMedia struct {
	io.ReaderAt
	io.Closer
	Size        int64
	MIME        string
	Duration    time.Duration
	Name        string
	Release     core.Release
	MediaSource core.MediaSource
	StoredMedia *core.MediaInfo
}

// KindLeaf is one playable leaf entry within a plugin kind container item.
type KindLeaf struct {
	Index    int
	Title    string
	Key      core.RatingKey
	Duration time.Duration
	Size     int64
	MIME     string
}

// KindStreams opens byte-addressable media and lists playable leaves for
// plugin-provided content kinds (spec §6.1). Callers authorize viewer access
// through viewer policy; nil on Host means plugin kind media is unavailable.
type KindStreams interface {
	OpenKind(ctx context.Context, viewer *core.Viewer, key core.RatingKey, accept []string) (*KindMedia, error)
	KindLeaves(ctx context.Context, viewer *core.Viewer, parent core.RatingKey) ([]KindLeaf, error)
}

// KindPart is one addressable file/part of a multi-part plugin kind item (#576).
type KindPart struct {
	Index    int
	Name     string
	MIME     string
	Size     int64
	Duration time.Duration
}

// KindPartStreams opens individual parts of a multi-part plugin kind item and
// lists declared parts without opening bytes (#576). Frontends and kind-media
// type-assert for it when serving per-part URLs.
type KindPartStreams interface {
	OpenKindPart(ctx context.Context, viewer *core.Viewer, key core.RatingKey, partIndex int, accept []string) (*KindMedia, error)
	KindParts(ctx context.Context, viewer *core.Viewer, key core.RatingKey) ([]KindPart, error)
}

// KindRefKeys maps between plugin RatingKeys and their ItemRefs for a viewer
// who may see them. Protocols that address plugin items by their ItemRef
// verbatim (the Stremio "pk:" identity, spec §2.2) use it to build catalog
// ids and to dispatch meta/stream requests back to the stored item. It is
// optional: frontends type-assert for it and 404 when the host does not
// implement it.
type KindRefKeys interface {
	KeyForRef(ctx context.Context, viewer *core.Viewer, ref core.ItemRef) (core.RatingKey, error)
	RefsForKeys(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey) (map[core.RatingKey]core.ItemRef, error)
}

// CinemaIntros returns playable trailers of other visible, unwatched movies
// to play before a feature the frontend has already authorized. An empty
// slice means cinema intros are off or none match.
type CinemaIntros interface {
	Trailers(context.Context, *core.Viewer, core.Device, core.Title, int) ([]Extra, error)
}

// Pre-roll placements relative to Cinema Trailers.
const (
	PrerollBeforeTrailers = core.PrerollBeforeTrailers
	PrerollAfterTrailers  = core.PrerollAfterTrailers
)

// Pre-roll request, clip and play values stay owned by core. Adapters
// exchange them through these aliases.
type PrerollRequest = core.PrerollRequest
type PrerollClip = core.PrerollClip
type PrerollPlay = core.PrerollPlay

// PrerollMediaInfo is the converted clip's media info: the stream
// description stored with the converted file, else what conversion
// guarantees with the measured size, duration, bitrate and picture size
// stored at publication. prerolls.convertArgs encodes every clip with
// libx264 -profile:v high -level:v 4.1 from yuv420p (8-bit 4:2:0), native
// AAC (LC) -ac 2 -ar 48000, and -movflags +faststart into MP4. The frame
// rate and the stream bitrates follow the source, so they are left out.
func PrerollMediaInfo(clip PrerollClip) MediaInfo {
	if clip.Info != nil && clip.Info.Video() != nil {
		info := *clip.Info
		info.Streams = slices.Clone(clip.Info.Streams)
		info.Estimated = false
		info.Container = cmp.Or(info.Container, "mp4")
		if info.Duration <= 0 {
			info.Duration = clip.Duration
		}
		if info.Size <= 0 {
			info.Size = clip.Size
		}
		if info.BitrateKbps <= 0 {
			info.BitrateKbps = clip.BitrateKbps
		}
		return info
	}
	faststart := true
	return MediaInfo{
		Container: "mp4", Duration: clip.Duration, Size: clip.Size, BitrateKbps: clip.BitrateKbps,
		OptimizedForStreaming: &faststart,
		Streams: []StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Profile: "high", Level: 41, BitDepth: 8, PixelFormat: "yuv420p",
				Width: clip.Width, Height: clip.Height, Default: true},
			{Index: 1, Type: "audio", Codec: "aac", Profile: "lc", Channels: 2, ChannelLayout: "stereo", SampleRate: 48000, Default: true},
		},
	}
}

// Prerolls are the owner's pre-rolls (#298), served as the first intro of
// a fresh movie or episode play. Intro reports the pre-roll before an item
// the front end already authorized (with its placement,
// PrerollBeforeTrailers or PrerollAfterTrailers), or false. Lookup and
// Open serve a ready pre-roll; it has no parent, and any signed-in viewer
// may play it. Started records a play once per selected attempt.
type Prerolls interface {
	Intro(ctx context.Context, viewer *Viewer, device Device, item ItemDetail, away bool) (Extra, string, bool, error)
	Lookup(ctx context.Context, key RatingKey) (Extra, bool)
	Open(ctx context.Context, key RatingKey) (io.ReadSeekCloser, time.Time, error)
	Started(ctx context.Context, viewer *Viewer, device Device, key RatingKey)
	Active(ctx context.Context) bool
	Pick(ctx context.Context, req PrerollRequest) (PrerollClip, bool)
	Clip(ctx context.Context, key RatingKey) (PrerollClip, bool)
	Thumb(ctx context.Context, key RatingKey) (string, bool)
	RecordPlay(ctx context.Context, play PrerollPlay)
}

// SubtitleOffer is one subtitle search result. ID is the only value a later
// Download accepts, and only for the title Search returned it for.
type SubtitleOffer struct {
	ID, Language, Name, Provider, Format, Author     string
	Downloads                                        int
	Rating                                           float64
	HearingImpaired, Forced, HashMatch, AITranslated bool
	// MachineTranslated is OpenSubtitles' machine_translated flag, kept
	// apart from AITranslated as Jellyfin reports both.
	MachineTranslated bool
}

// SubtitleCatalog searches and downloads sidecars. Download fetches only an
// offer Search returned for that title. It does not prefetch.
type SubtitleCatalog interface {
	Enabled() bool
	Search(context.Context, *core.Viewer, core.Device, core.RatingKey, string) ([]SubtitleOffer, error)
	Download(context.Context, *core.Viewer, core.Device, core.RatingKey, string) (int, error)
	OpenFormat(id, format string) (io.ReadCloser, string, error)
	OpenFormatFrom(id, format, source string) (io.ReadCloser, string, error)
	CachedSidecars(ctx context.Context, t *Title, u *User, embedded []StreamInfo) []StreamInfo
	SearchSubtitles(ctx context.Context, t *Title, u *User, lang, release string) ([]SubtitleSearchOffer, error)
	DownloadSubtitle(ctx context.Context, t *Title, u *User, id int64) (StreamInfo, error)
	UploadSubtitle(ctx context.Context, t *Title, u *User, filename, format, language string, body []byte) (StreamInfo, error)
	DeleteSubtitle(ctx context.Context, key RatingKey, u *User, stream StreamInfo) error
}

// SubtitlePlaybackTarget identifies the source selected by the subtitle request.
type SubtitlePlaybackTarget struct {
	SessionID, MediaSourceHandle string
	DefaultSource                bool
}

// PlaybackSubtitleDownloader resolves and revalidates the selected play around
// the provider request. A request without a play can still cache a sidecar.
type PlaybackSubtitleDownloader interface {
	DownloadForPlayback(context.Context, SessionAccess, RatingKey, string, SubtitlePlaybackTarget) (int, error)
}

// SubtitleSidecarSource resolves cached OpenSubtitles and synchronized sidecars.
type SubtitleSidecarSource interface {
	OpenFormat(string, string) (io.ReadCloser, string, error)
}

// CachedEpisodeSidecarBatch shares cached subtitle lookups across episode titles.
type CachedEpisodeSidecarBatch interface {
	WithCachedEpisodeSidecars(context.Context, []Title) context.Context
}

// SubtitleSidecarCatalog is optionally implemented by Host.Subtitles: the sidecars
// already cached for a title and viewer, without network access, skipping
// streams embedded already lists (by ExternalURL) or covers (by language).
type SubtitleSidecarCatalog interface {
	CachedSidecars(ctx context.Context, t *Title, u *User, embedded []StreamInfo) []StreamInfo
}

// CachedReleaseSidecarCatalog tops up media already bound to a concrete release.
type CachedReleaseSidecarCatalog interface {
	CachedReleaseSidecars(context.Context, *Title, *User, MediaInfo, core.Release) []StreamInfo
}

// SubtitleSearchOffer is one subtitle search result.
type SubtitleSearchOffer struct {
	ID              int64  // provider file id, passed back to DownloadSubtitle
	Language        string // ISO 639-1
	Title           string // release or file name
	Provider        string // "OpenSubtitles"
	Score           int
	HearingImpaired bool
	Forced          bool
	PerfectMatch    bool // matched the playing file's hash or release
	// MachineTranslated marks an AI or machine translation.
	MachineTranslated bool
}

// SubtitleSidecarSearch is optionally implemented by Host.Subtitles: on-demand
// subtitle search and pick returning a sidecar stream.
type SubtitleSidecarSearch interface {
	SearchSubtitles(ctx context.Context, t *Title, u *User, lang, release string) ([]SubtitleSearchOffer, error)
	// DownloadSubtitle fetches an offer returned by SearchSubtitles for t
	// and returns its sidecar stream; ErrNotFound for unknown offers.
	DownloadSubtitle(ctx context.Context, t *Title, u *User, id int64) (StreamInfo, error)
}

// SubtitleSidecarUpload is optionally implemented by Host.Subtitles:
// viewer-uploaded sidecar subtitles.
type SubtitleSidecarUpload interface {
	UploadSubtitle(ctx context.Context, t *Title, u *User, filename, format, language string, body []byte) (StreamInfo, error)
}

// Extra describes a trailer or clip. Key is the item
// identity; Source and SourceID describe the upstream reference, not a resolved
// URL or credentials. Plex media and part identifiers remain adapter-owned.
type Extra struct {
	Key, ParentKey                          core.RatingKey
	Title, Kind, Source, SourceID, Language string
	Official                                bool
	PublishedAt                             time.Time
	Duration                                time.Duration
	Height                                  int
	Preroll                                 *PrerollClip
	ClientOnly                              bool // playback requires the viewer's device
	ActivePicture                           *ActivePicture
}
type ItemDetail struct {
	Collection *core.Collection
	Playlist   *core.Playlist
	Title      core.Title
	UserData   core.WatchStatus
	// Unavailable is the plugin-declared reason playback is blocked.
	Unavailable *core.ItemUnavailable
	// CanPlay reflects current playback authorization when known. Nil means the
	// verified peer or policy result is unavailable. It does not guarantee a
	// source, codec, stream slot or transcode capacity will be available.
	CanPlay *bool
	// CanRead reflects current reading authorization for book items when known.
	// Nil on non-book items.
	CanRead *bool
	Tracks  []core.StreamInfo
	// TracksEstimated marks a set containing synthesized playback estimates.
	// These streams must not be presented as facts about a resolved source.
	TracksEstimated bool
	Images          []Image
	// ImagesAuthoritative reports whether Images describes the currently selected
	// authorized artwork. Background discovery may add alternatives later.
	ImagesAuthoritative bool
	Versions            []Version
	// Chapters carries probed or declared chapter markers for the item (for
	// example embedded audiobook chapters or part-derived chapters).
	Chapters []core.Chapter
	Markers  []Marker
	// MarkerMedia is the source whose timeline Markers was read for. An
	// estimate means that no source is known yet.
	MarkerMedia core.MediaInfo
	Extras      []Extra
}

// ResolvedEventSubject is viewer-authorized current data for an event entity.
// PersonFacetID shares the namespace used by person facets.
type ResolvedEventSubject struct {
	Ref           FavoriteRef
	PersonFacetID string
	Favorite      bool
	UserData      *core.WatchStatus
}

// ExternalRequest identifies an IMDb title with an optional canonical episode.
// Season and Episode must either both be set or both omitted.
type ExternalRequest struct {
	Source          string
	ID              string
	Type            core.MediaType
	Season, Episode *int
}

// CollectionQuery requests viewer-scoped collection pagination. A nonpositive
// Limit defaults to 50; larger requests are capped at 500.
type CollectionQuery struct {
	Order core.CollectionOrderRequest
	// MatchTitle applies the protocol's title predicate before counting and paging.
	MatchTitle func(string) bool
	// CountOnly returns the matching total without constructing an output page.
	CountOnly bool
	// AuthoredOnly omits catalogue franchises from this listing.
	AuthoredOnly bool
	// ServerOnly omits profile-owned collections before constructing a page.
	ServerOnly bool
	// IndexedOnly refuses fallback walks over all collection members.
	IndexedOnly bool
	// ExistsOnly stops after the first visible collection; Total is then 0 or 1.
	ExistsOnly bool
	// All lists every visible collection in one pass, ignoring Limit:
	// collection specs are read together and visibility is evaluated once
	// for the whole set, so the statements do not grow with the number of
	// collections. For listings a client reads in full (a Stremio manifest).
	All bool
	// NamesOnly requests collection identities and names without artwork or
	// display counts. A positive ChildCount may represent member presence.
	NamesOnly bool
	// NoTotal skips computing an exact total when the caller pages by cursor
	// or limit+1 (e.g. Vela's continuation token).
	NoTotal bool
	// After seeks from the last visible collection for a cursor client.
	// Offset remains available when the collection source cannot seek.
	// Revision binds a continuation to its original collection order.
	Revision      string
	After         core.RatingKey
	ViewID        string
	Query         string
	Types         []core.MediaType
	Offset, Limit int
}
type CollectionPage struct {
	Items    []core.Collection
	Total    int
	Revision string
}

// PageQuery defaults nonpositive Limit to 50 and caps it at 500.
type PageQuery struct {
	// NamesOnly skips sample-title reads on catalogue facet pages.
	NamesOnly           bool
	Offset, Limit       int
	Query               string
	Level               string
	Sort                core.SortSpec // Used by playlist header listings.
	StoredPlaylistsOnly bool          // Excludes rule-based playlists before paging.
}

// PlaylistPage is one viewer's own playlists. Item keys are titles that
// viewer is allowed to see, in playlist order.
type PlaylistPage struct {
	Items    []core.Playlist
	Total    int
	Revision string
}

// ErrBadPlaylist is an invalid playlist name, index, or empty change.
var ErrBadPlaylist = errors.New("invalid playlist request")

// MaxPlaylistEntries is the maximum number of entries permitted in a viewer
// playlist created or extended through the ViewerPlaylists contract.
const MaxPlaylistEntries = 5000

// PlaylistChildScanLimit also bounds scans with non-playable or hidden children.
const PlaylistChildScanLimit = 4 * MaxPlaylistEntries

var (
	// ErrPlaylistReadOnly marks mutations on read-only playlists (such as smart
	// playlists or protected system playlists). It wraps ErrUnauthorized so
	// existing surfaces that reject protected mutations as unauthorized keep
	// their behavior while newer surfaces can report a read-only conflict.
	ErrPlaylistReadOnly = fmt.Errorf("%w: playlist read only", ErrUnauthorized)
	// ErrPlaylistTooLarge rejects playlist creation or additions that would
	// exceed MaxPlaylistEntries.
	ErrPlaylistTooLarge = core.ErrPlaylistTooLarge
	// ErrPlaylistUnsupportedKind rejects playlist entries whose title kind is
	// neither playable nor expandable to playable episodes.
	ErrPlaylistUnsupportedKind = errors.New("unsupported playlist entry kind")
)

// PlaylistEntry pairs a stable entry identifier with a visible playlist title.
type PlaylistEntry struct {
	EntryID   string
	StorageID int64
	Title     core.Title
	// Occurrence is the zero-based position among visible entries of this title.
	Occurrence int
	// AddedAt is when the entry was added; zero when unknown.
	AddedAt time.Time
}

// PlaylistContents is a viewer's playlist metadata paired with its visible
// entries in playlist order.
type PlaylistContents struct {
	Playlist core.Playlist
	Entries  []PlaylistEntry
}

// PlayContexts remembers what a viewer plays *from* (an album, an artist, a
// playlist, their liked songs) for Recently played, keeping the newest few.
type PlayContexts interface {
	RecordPlayContext(ctx context.Context, viewer *core.Viewer, ref PlayContextRef) error
	RecentPlayContexts(ctx context.Context, viewer *core.Viewer, limit int) ([]RecentPlayContext, error)
}

// PlayContextRef names a play context: a title (album, artist, show), a
// playlist, or a liked list by role ("favorites" with Role "track").
type PlayContextRef struct {
	Kind string // "title", "playlist", "favorites"
	Key  core.RatingKey
	Role string
}

// RecentPlayContext is one play context resolved for the viewer.
type RecentPlayContext struct {
	Kind     string
	Title    *Title
	Playlist *core.Playlist
	Role     string
	PlayedAt time.Time
}

// TitleContinuations say what plays after a playable title when a queue
// ends (radio), from the title's source. Asked as the queue nears its end.
type TitleContinuations interface {
	PluginContinuation(ctx context.Context, viewer *core.Viewer, key core.RatingKey, limit int) ([]Title, error)
	ContinuationAvailable() bool
}

// TitleLyrics reads a playable title's lyrics from its source (a kind
// plugin that declares them). Asked when a viewer opens the lyrics.
type TitleLyrics interface {
	TitleLyrics(ctx context.Context, viewer *core.Viewer, key RatingKey) (Lyrics, error)
	// LyricsAvailable reports whether any source can answer at all.
	LyricsAvailable(ctx context.Context) bool
}

// LyricAvailability describes what is already known about a title's lyrics.
type LyricAvailability uint8

const (
	LyricsAbsent LyricAvailability = iota
	LyricsPossible
	LyricsPlain
	LyricsTimed
)

// TitleLyricsHint reports availability from the projected title and in-memory
// answers. It performs no I/O and is safe to call for each title in a page.
type TitleLyricsHint interface {
	TitleLyricsAvailability(t Title) LyricAvailability
}

// FavoriteTitles lists a viewer's liked titles of one role (tracks for Liked
// Songs, albums, artists they follow, movies…) one page at a time, in the
// viewer's order. A page reads only that viewer's likes of that role.
type FavoriteTitles interface {
	FavoriteTitles(ctx context.Context, viewer *core.Viewer, q FavoriteTitlesQuery) (FavoriteTitlesPage, error)
}

// FavoriteTitlesQuery names the role ("track", "album", "artist", "movie" …),
// where to continue and how many to return.
type FavoriteTitlesQuery struct {
	Role   string
	Cursor string
	Limit  int
}

// FavoriteTitlesPage is one page; Total counts the viewer's likes of the role.
type FavoriteTitlesPage struct {
	Items []LikedTitle
	Next  string
	Total int
}

// LikedTitle is one liked title and when it was liked.
type LikedTitle struct {
	Title   Title
	LikedAt time.Time
}

// ErrBadFavoritesCursor rejects a cursor this server did not issue.
var ErrBadFavoritesCursor = errors.New("bad favorites cursor")

// TitlePlaylistMembership reports one viewer playlist and every visible entry
// identifier within it that references the queried title.
type TitlePlaylistMembership struct {
	Playlist core.Playlist
	EntryIDs []string
}

// PlaylistAvailability reports whether viewer playlists are backed by storage.
type PlaylistAvailability interface {
	PlaylistsAvailable() bool
}

// ViewerPlaylists exposes viewer-owned playlists with stable entry identities,
// show/season expansion, rename, and per-title membership lookup. All reads
// and mutations enforce viewer visibility policy before counting or indexing.
// ViewerPlaylistEditor edits a viewer-owned playlist's name and description
// (nil leaves a field as it is).
type ViewerPlaylistEditor interface {
	EditViewerPlaylist(ctx context.Context, viewer *core.Viewer, key core.RatingKey, name, summary *string) (*core.Playlist, error)
}

type ViewerPlaylists interface {
	PlaylistLibrary
	ViewerPlaylistContents(ctx context.Context, viewer *core.Viewer, key core.RatingKey) (PlaylistContents, error)
	CreateViewerPlaylist(ctx context.Context, viewer *core.Viewer, name string, items []core.RatingKey) (*core.Playlist, error)
	RenameViewerPlaylist(ctx context.Context, viewer *core.Viewer, key core.RatingKey, name string) (*core.Playlist, error)
	AddViewerPlaylistEntries(ctx context.Context, viewer *core.Viewer, key core.RatingKey, items []core.RatingKey) (int, error)
	RemoveViewerPlaylistEntry(ctx context.Context, viewer *core.Viewer, key core.RatingKey, entryID string) error
	MoveViewerPlaylistEntry(ctx context.Context, viewer *core.Viewer, key core.RatingKey, entryID, afterEntryID string) error
	TitlePlaylists(ctx context.Context, viewer *core.Viewer, titleKey core.RatingKey) ([]TitlePlaylistMembership, error)
}

// PlaylistEntryEditor resolves protocol identifiers against one ordered visible
// snapshot. The resulting storage identities are checked again under the write lock.
type PlaylistEntryEditor interface {
	EditPlaylistEntries(context.Context, *core.Viewer, core.RatingKey, func([]PlaylistEntry) (PlaylistMutation, error)) error
}

// PlaylistLibrary is the viewer's playlists. Remove and move indexes are
// positions in the visible item list, never raw storage positions that
// include titles hidden from this viewer.
type PlaylistLibrary interface {
	Playlists(context.Context, *core.Viewer, PageQuery) (PlaylistPage, error)
	CreatePlaylist(context.Context, *core.Viewer, string, []core.RatingKey) (*core.Playlist, error)
	AddPlaylistItems(context.Context, *core.Viewer, core.RatingKey, []core.RatingKey) error
	RemovePlaylistItem(context.Context, *core.Viewer, core.RatingKey, int) error
	MovePlaylistItem(context.Context, *core.Viewer, core.RatingKey, int, int) error
	DeletePlaylist(context.Context, *core.Viewer, core.RatingKey) error
}

// PlaylistEdit updates only explicitly supplied fields. Its storage stays
// owned by core.
type PlaylistEdit = core.PlaylistEdit

// PlaylistMutation addresses members by stable item identity. Its storage
// stays owned by core.
type PlaylistMutation = core.PlaylistMutation

// PlaylistEditor is the optional playlist field-edit capability a playlist
// store may expose.
type PlaylistEditor interface {
	EditPlaylist(context.Context, int64, RatingKey, PlaylistEdit) (*Playlist, error)
}

// PlaylistMutator is the optional identity-addressed playlist mutation
// capability a playlist store may expose.
type PlaylistMutator interface {
	MutatePlaylist(context.Context, int64, RatingKey, PlaylistMutation) (*Playlist, int, error)
}

// SmartPlaylists persists a section query for evaluation at read time.
type SmartPlaylists interface {
	CreateSmartPlaylist(ctx context.Context, userID int64, title, uri string) (*Playlist, error)
}

type NotInterestedEntry struct {
	Key     core.RatingKey
	AddedAt time.Time
}
type NotInterestedPage struct {
	Items []NotInterestedEntry
	Total int
}

// Experience applies viewer policy before returning any data. Browse operations
// must not resolve or open a release. Policy is applied before pagination and limits.
type Experience interface {
	ExperienceServices
	LibraryGUIDs() LibraryGUIDs
	LibraryMetadata() LibraryMetadata
	MarkerRanges
	// PublishedViews lists protocol-published libraries without viewer policy.
	// Callers must apply the real viewer's restrictions before serving them.
	PublishedViews(context.Context) ([]View, error)
	Views(context.Context, *core.Viewer) ([]View, error)
	Collections(context.Context, *core.Viewer, core.Device, CollectionQuery) (CollectionPage, error)
	NotInterested(context.Context, *core.Viewer, core.Device, PageQuery) (NotInterestedPage, error)
	NotInterestedItem(context.Context, *core.Viewer, core.Device, core.RatingKey) (NotInterestedEntry, error)
	// ResolveExternal resolves an IMDb ID without opening a release, and returns
	// a key only after enforcing current viewer and inherited-show policy.
	ResolveExternal(context.Context, *core.Viewer, core.Device, ExternalRequest) (core.RatingKey, error)
	Rows(context.Context, RowRequest) ([]Row, error)
	Item(context.Context, ItemRequest) (ItemDetail, error)
	Children(context.Context, *core.Viewer, core.Device, core.RatingKey, ItemQuery) (core.Page, error)
	LibraryItems(context.Context, *core.Viewer, core.Device, string, ItemQuery) (core.Page, error)
	Similar(context.Context, *core.Viewer, core.Device, core.RatingKey, ItemQuery) (SearchPage, error)
	Ancestors(context.Context, *core.Viewer, core.Device, core.RatingKey) ([]core.Title, error)
	Facets(context.Context, *core.Viewer, core.Device, string, string) ([]core.FacetValue, error)
	ResolveFacet(context.Context, *core.Viewer, core.Device, string, string, string) (core.FacetValue, error)
	// PersonFacetIDs returns IDs only for credited people of an authorized title.
	// Episode-only credits may not appear in library-wide Facets or ResolveFacet.
	// Requests are bounded to 256 positive TMDB IDs; missing credits are omitted.
	PersonFacetIDs(context.Context, *core.Viewer, core.Device, core.RatingKey, []int64) (map[int64]string, error)
	// NamedFacetIDs resolves exact genre or studio names on one visible title.
	// A request contains at most 256 nonempty names; missing names are omitted.
	NamedFacetIDs(context.Context, *core.Viewer, core.Device, core.RatingKey, string, []string) (map[string]string, error)
	Search(context.Context, *core.Viewer, core.Device, string, ItemQuery) (SearchPage, error)
	UserData(context.Context, *core.Viewer, []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error)
	SetPlayed(context.Context, *core.Viewer, core.RatingKey) error
	SetUnplayed(context.Context, *core.Viewer, core.RatingKey) error
	SetFavorite(context.Context, *core.Viewer, core.RatingKey, bool) error
	SetNotInterested(context.Context, *core.Viewer, core.RatingKey, bool) error
	SetWatchlist(context.Context, *core.Viewer, core.RatingKey, bool) error
	SetEntityFavorite(context.Context, *core.Viewer, FavoriteRef, bool) error
	EntityFavorites(context.Context, *core.Viewer, []FavoriteRef) (map[FavoriteRef]bool, error)
	ResolveEventSubject(context.Context, *core.Viewer, core.Device, FavoriteRef) (ResolvedEventSubject, error)
	SetRating(context.Context, *core.Viewer, core.RatingKey, float64) error
	SetLikes(context.Context, *core.Viewer, core.RatingKey, *bool) error
	RemoveFromContinue(context.Context, *core.Viewer, core.RatingKey) error
}

// ContinueCard is what a client saw on the card it asks to remove.
type ContinueCard = core.ContinueCard

// ContinueDismisser is an optional interface implemented by Experience hosts
// that check a Continue Watching or Next Up card before removing it. It
// reports false, and removes nothing, when the viewer has watched the title or
// another episode of its show since the card was drawn.
type ContinueDismisser interface {
	DismissContinue(context.Context, *core.Viewer, core.RatingKey, ContinueCard) (bool, error)
}

// ReadingProgressWriter is an optional interface implemented by Experience
// hosts that persist book reading progress alongside video/audio watch state.
type ReadingProgressWriter interface {
	SetReadingProgress(ctx context.Context, viewer *core.Viewer, key core.RatingKey, progress core.ReadingProgress) error
}

// TitleBatchReader is an optional interface implemented by Experience hosts
// that batch-authorize and return titles for a list of rating keys without
// per-item detail enrichment, user-data, or artwork queries.
type TitleBatchReader interface {
	BatchTitles(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey) ([]core.Title, error)
}

type PlayIntent struct {
	// StartOver is an explicit request to replace the prior resume position.
	StartOver bool `json:",omitempty"`
	// OriginalPlayback declares an installed demux/decoder runtime independently
	// of native media element capabilities. Originals are pinned for byte reads.
	OriginalPlayback *OriginalPlaybackCapabilities

	Estimate bool
	Options  core.DecideOptions
	// ReadChapters resolves deferred container chapters for an explicit detail request.
	ReadChapters bool
	// ReadTracks allows DetailWarmer to use inferred caps when a client
	// reads a detail page with its media sources.
	ReadTracks bool `json:",omitempty"`
	// ExactVersion treats PlanRequest.Version as a scoped opaque handle and
	// refuses any substitute release, including during later source failover.
	ExactVersion bool
	// AllowVersionFallback lets a new playback start use a previously issued
	// version handle even after it leaves the current list, and try another
	// copy of the same version, then Auto, when the selected copy cannot open.
	AllowVersionFallback bool
	// KeepVersion is for an app that asks for this version and no other. It still
	// permits lookup of a previously issued handle.
	KeepVersion bool
	// AutoVersion marks an ExactVersion handle that Auto chose rather than
	// the viewer: it opens that release, then fails over like Auto.
	AutoVersion bool
	// Set flags distinguish omitted choices from stream index zero and
	// an explicit subtitle-off choice (SubtitleStream == -1).
	AudioSet    bool
	SubtitleSet bool
	// SubtitlePicked is set by the broker: the request left the subtitle open,
	// and the viewer picked one for this title by hand before.
	SubtitlePicked bool `json:",omitempty"`
	// AudioOrdinal and SubtitleOrdinal select a zero-based position among the
	// opened, probed source's audio or subtitle streams, in source order (the
	// order a client's track inventory lists them). SubtitleOrdinal -1
	// explicitly disables subtitles. Nil preserves normal preferences. A
	// position the source cannot honour is no choice: viewer rules pick.
	AudioOrdinal    *int
	SubtitleOrdinal *int
	// AudioLanguage is the language a client picked from an unprobed
	// version's list, where no track position exists yet. The opened source
	// plays its best track in that language; without one, the normal
	// preferences apply. An explicit track (AudioSet, AudioOrdinal) wins.
	AudioLanguage   string `json:",omitempty"`
	Position        time.Duration
	ClientSessionID string
	PlaybackID      string
	// RetrySessionID is the previous broker binding named by PlaybackInfo.
	RetrySessionID string
	// AllowTranscoding is nil for the existing default; false forbids video
	// or audio transcoding while retaining any allowed direct-stream remux.
	AllowTranscoding *bool
	// PreferRemux asks for a copy-only remux when source changes would
	// otherwise disrupt the client. The broker still decides whether it applies.
	PreferRemux bool
	// Queued opens the next item of the device's play queue ahead of time
	// (gapless audio). It plays beside the device's current session and
	// replaces it only when it is first observed playing; preloading its
	// media does not. It never counts as a second stream.
	Queued bool
	// ViewerPlay marks a request that starts playback. The broker marks its
	// source preparation as explicit Play for admission. Detail estimates,
	// queue prefetches and media HEAD probes leave ViewerPlay unset.
	ViewerPlay bool
	// AdaptiveHLS allows Vela to open a slow client link on a temporary
	// encoded rendition while retaining the existing copied output.
	AdaptiveHLS bool
	// PlaybackInfoPlay lets a subsequent file read on this binding count
	// as a startup attempt for Infuse. It does not change source preparation.
	PlaybackInfoPlay bool
	// DeclaredCaps marks Caps built from this request's complete device
	// declaration (a Jellyfin/Emby PlaybackInfo DeviceProfile, a Silo
	// capability body). The broker keeps the latest such caps per device so
	// a later detail page can warm the title with exactly what Play sends
	// (DetailWarmer); generic caps are never remembered.
	DeclaredCaps bool
	Hints        *PlayHints
}

// PlayHints carries Plex-specific selections that cannot be represented by
// neutral stream indexes. Only the Plex adapter should populate it.
type PlayHints struct {
	ManualSubtitle    bool // explicit request or stored manual choice, before preferences
	Collection        string
	MediaIndex        int
	PartReleaseID     string
	AudioSelection    int
	SubtitleSelection int
	SubtitleSet       bool
	SubtitleStream    *core.StreamInfo
}

type StreamFormat string

// ErrTranscodeCapacity classifies an exhausted shared encoder budget.
var ErrTranscodeCapacity = errors.New("transcode capacity exhausted")

// TranscodeCapacityError carries a suggested retry delay. Capacity is checked
// atomically at stream start and is not reserved by an earlier Plan.
type TranscodeCapacityError struct {
	RetryAfter time.Duration
	Cause      error
}

func (e *TranscodeCapacityError) Error() string        { return ErrTranscodeCapacity.Error() }
func (e *TranscodeCapacityError) Unwrap() error        { return e.Cause }
func (e *TranscodeCapacityError) Is(target error) bool { return target == ErrTranscodeCapacity }

const (
	StreamDirect StreamFormat = "direct"
	StreamHLS    StreamFormat = "hls"
	StreamDASH   StreamFormat = "dash"
	StreamHTTP   StreamFormat = "http"
)

const (
	// SiloLiveRecoveryPrefix reserves a scoped HLS namespace for the replacement timeline.
	SiloLiveRecoveryPrefix   = "segment/silo-recovery-"
	SiloLiveRecoveryPlaylist = SiloLiveRecoveryPrefix + "index.m3u8"
)

// StreamRequest describes output, not an upstream URL or credential. The
// broker owns the input, decision and stream grant.
// VelaABRHint describes the delivery budget of a native playback request.
type VelaABRHint struct {
	SustainableBitrateKbps int    `json:"sustainableBitrateKbps"`
	EstimateSource         string `json:"estimateSource"`
	NetworkClass           string `json:"networkClass"`
	Viewport               struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"viewport"`
}

// VelaOpeningVariant is the admitted start and its reason code.
type VelaOpeningVariant struct {
	Rung   HLSRung
	Reason string
}

type VelaOpeningDecision = core.VelaOpeningDecision

type VelaDirectOpeningAdmitter interface {
	VelaDirectOpeningFits(context.Context, SessionAccess, string, *VelaABRHint) (bool, VelaOpeningDecision)
}

type StreamRequest struct {
	// FinishHLSHandover receives a callback that releases the outgoing seek
	// generation after the replacement plan has been published.
	FinishHLSHandover *func() `json:"-"`

	VelaABR           *VelaABRHint        `json:",omitempty"`
	VelaOpening       *VelaOpeningVariant `json:"-"`
	VelaOpeningReason func(string) string `json:"-"`
	VelaFileOpening   VelaOpeningDecision `json:"-"`

	// StartedDecision receives the actual output on successful conversion.
	// Playback DTOs use it when the stream differs from the advisory plan.
	StartedDecision *Decision

	// AdaptiveHLS opts into rendition selection by the HLS player.
	AdaptiveHLS bool
	// AdaptiveMaxBitrate is the client-requested peak in bits per second.
	// Vela clamps estimates below the lowest policy-eligible rendition.
	AdaptiveMaxBitrate int
	// KeepAdaptiveRendition carries the active rendition across a seek or
	// track change while leaving later switches to the player.
	KeepAdaptiveRendition bool

	// ExpectedOriginalRevision is set by a stable media URL resolving to a
	// direct-file grant. Empty requires the first representation.
	ExpectedOriginalRevision *string
	// PrepareOnly keeps original-file delivery authorized while preparing HLS.
	PrepareOnly bool

	// Track changes are source stream indices, validated before output restart.
	AudioStream, SubtitleStream *int
	// BurnImageSubtitles burns a selected image subtitle (PGS, VobSub, DVB)
	// into segmented output even when the client can render it separately.
	BurnImageSubtitles bool
	// ReencodeVideo replaces a copied video stream with an encoded one: the
	// client could not play the copy (a transcode rung of a replan ladder).
	ReencodeVideo bool
	// CopyRecovery carries the delivery evidence for a same-source HLS restart.
	CopyRecovery *HLSCopyDelivery
	// StartupRetry replaces a path after the player failed to start it.
	StartupRetry bool
	// RestoreVideoCopy selects the copied HLS output kept beside a temporary
	// Vela opening. The broker rechecks normal codec and policy constraints.
	RestoreVideoCopy bool
	// FixedQualityRung selects a published Vela rendition for this HLS presentation.
	FixedQualityRung string `json:",omitempty"`
	// MaxHeight is a viewer's quality pick for a segmented stream: the video
	// is encoded no taller than it. A pick of 0 lifts an earlier cap. Nil
	// leaves the session's quality as it is.
	MaxHeight *int
	// StreamMaxWidth and StreamMaxHeight tighten a MediaBrowser stream's ceilings.
	// StreamSizeHint limits encoding only unless the session selected an Infuse preset.
	StreamMaxWidth, StreamMaxHeight int
	StreamSizeHint                  bool
	// LazyStart leaves the encoder idle until a rendition is requested.
	LazyStart bool
	// NoEncoderWait returns a retryable capacity error instead of queuing
	// inside an interactive version switch's command deadline.
	NoEncoderWait bool
	// PrimeOpening starts one HLS rendition after admission,
	// without waiting for a media request or blocking publication of the plan.
	PrimeOpening bool
	// PrimeAdaptiveBurnIn primes a newly created adaptive VOD HLS output
	// when its delivery decision burns subtitles into the video.
	PrimeAdaptiveBurnIn bool
	// Continuous uses one uniform segment clock, without adaptive discontinuities.
	Continuous bool
	// FullTimeline publishes an HLS playlist that spans the whole title from
	// zero, as Jellyfin does, even when Position is a resume point. The client
	// seeks its player to Position; the encoder starts at the segment it asks
	// for. Position still records where the viewer starts.
	FullTimeline    bool
	Format          StreamFormat
	Position        time.Duration
	SegmentDuration time.Duration
}
type PlanRequest struct {
	// Version is a resolver-issued variant ID in legacy mode, or a scoped
	// VersionHandles handle when ExactVersion is set. Empty selects automatically.
	Version string
	// ResolvedRelease is the release id just returned by VersionHandles.Resolve
	// for Version, in this process. Plan checks that the handle row still names
	// that release and does not list offers again. Callers that did not resolve
	// leave it empty, and Plan validates the offer itself.
	ResolvedRelease string
	// ListedRelease binds an authorized source offer to the concrete release
	// it advertised for Version, independently of subsequent slot rankings.
	ListedRelease string
	// ExpectedSourceETag binds playback to a previously offered resolved source.
	// It is not an authorization credential. A missing or changed source fails
	// closed instead of resolving a different release.
	ExpectedSourceETag string
	// DetailSource is an opaque, scoped handle returned by DetailPlan.
	DetailSource string
	Viewer       *core.Viewer
	Device       core.Device
	Protocol     Protocol
	Item         core.RatingKey
	// Channel is the stable Host.LiveTV channel ID. Exactly one of Item,
	// Channel, or DirectLive must be supplied.
	Channel    string
	DirectLive *DirectLiveTarget
	Multiview  *MultiviewTarget
	Caps       core.ClientCaps
	Intent     PlayIntent
	// VelaClientOpening leaves the initial title rendition to the client
	// route budget. Every rendition reads the same source bytes.
	VelaClientOpening bool
}
type AutoSelectionReason = core.AutoSelectionReason

const (
	AutoConnectionEstimate = core.AutoConnectionEstimate
	AutoSourceDelivery     = core.AutoSourceDelivery
	AutoResumeSource       = core.AutoResumeSource
	AutoSourceSelection    = core.AutoSourceSelection
	AutoVersionUnavailable = core.AutoVersionUnavailable
	AutoSourceBelow4K      = core.AutoSourceBelow4K
	AutoEncoderBusy        = core.AutoEncoderBusy
	AutoEncoderDisabled    = core.AutoEncoderDisabled
)

type PlayPlan struct {
	// PrerollSource is the source staged by an intro-only preparation.
	PrerollSource string `json:"-"`
	// DeliveryUnchanged is set by a version command that only changed the
	// selection. Keep the active media URL, transport and timeline.
	DeliveryUnchanged          bool
	AutoSelectionReason        AutoSelectionReason
	SourceChosenAt, DecisionAt time.Time
	ID                         string
	Estimated                  bool
	Media                      core.MediaInfo
	Decision                   core.Decision
	// SelectedSubtitle holds the text subtitle stream selected for the client
	// to render beside the video when Decision.SubtitleStream was cleared to
	// -1 so the video encoder never burns it in. Nil means
	// Decision.SubtitleStream is already the authoritative selection.
	SelectedSubtitle *int
	// Alternatives are evaluated against this same source and client policy.
	// DirectPlay, DirectStream, Transcoding are evaluated against this same source.
	DirectPlay, DirectStream, Transcoding bool
	// VideoTranscodingOff reports that video re-encoding is disabled for movies
	// and shows (audio/subtitle conversion and remuxing may still run).
	VideoTranscodingOff bool
	// HLS reports whether this resolved source can be delivered as HLS under
	// the declared client profile. Encoder capacity is checked at stream start.
	HLS bool
	// HLSContainer is the authoritative segment container from the resolved HLS
	// output decision (mpegts, fmp4, or mkv). Empty means unknown or ineligible;
	// it is not the source container or an encoder-capacity reservation.
	HLSContainer string
	// HLSEncodesVideo describes the HLS path when it differs from Decision.
	HLSEncodesVideo bool
	// HTTP reports whether this resolved source can be delivered as a
	// progressive HTTP transcode stream under the declared client profile.
	HTTP bool
	// HTTPContainer is the authoritative container from the resolved HTTP
	// progressive transcode decision (for example mp4, aac, mp3, ogg, mkv).
	HTTPContainer string
	// ETag identifies the resolved immutable source when available; it is
	// empty when the backend cannot prove a stable source identity.
	ETag string
	// DetailSource is a scoped, expiring handle for the resolved source.
	DetailSource string
	// VersionHandle is the opaque VersionHandles ID for the admitted version
	// when one was resolved or matched for this plan.
	VersionHandle string
	// VersionCaps carries source selection caps to the deferred menu.
	VersionCaps *core.ClientCaps `json:"-"`
	// ReleaseID is the internal resolved release identity used by frontends
	// to correlate the admitted source with offered VersionSlots (never
	// exposed directly on external APIs).
	ReleaseID string
	// ReleaseName is the viewer-facing display name of the admitted source.
	ReleaseName string
	// SourceOrigin is the display name of the service supplying the admitted source.
	SourceOrigin string
	// OriginalOverClientCap is the direct-play decision for this source that
	// only the client's own streaming cap (Vela client.maxBitrate) ruled out;
	// owner caps still admit it. Frontends offer it as an explicit, unselected
	// choice. Nil when the original is selected, within the cap, or not
	// playable for another reason.
	OriginalOverClientCap *core.Decision
}

// SubtitleStream reports the subtitle stream selected for this play plan,
// preserving a side-rendered text track when Decision.SubtitleStream was
// cleared to keep the video decision burn-free.
func (p PlayPlan) SubtitleStream() int {
	if p.SelectedSubtitle != nil {
		return *p.SelectedSubtitle
	}
	return p.Decision.SubtitleStream
}

// DetailPlanner resolves a playable single item within a bounded admission
// budget. It returns source facts without creating a frontend session. The
// caller must separately obtain a scoped lazy stream capability.
type DetailPlanner interface {
	DetailPlan(ctx context.Context, request PlanRequest) (PlayPlan, error)
	ResolveDetailSource(ctx context.Context, scope VersionScope, handle string) (DetailSourceTarget, error)
	MatchDetailSession(ctx context.Context, scope VersionScope, handle, sessionID string) error
}

// StaleDetailResolver identifies an expired detail-source handle that belonged
// to the same authenticated viewer, device, and surface for an accessible item.
type StaleDetailResolver interface {
	ResolveStaleDetailParent(ctx context.Context, scope VersionScope, handle string) (RatingKey, error)
}

// SubtitleURLRequest describes one subtitle stream URL to authorize in a batch.
type SubtitleURLRequest struct {
	Index  int
	Format string
}

// SubtitleURLBatch authorizes multiple subtitle stream URLs for one session
// with a single viewer and policy check. Entries that cannot be delivered are
// returned as empty strings in the corresponding slice position.
type SubtitleURLBatch interface {
	SubtitleURLs(ctx context.Context, access SessionAccess, sessionID string, reqs []SubtitleURLRequest) ([]string, error)
}

type DetailSourceTarget struct {
	Item RatingKey
	ETag string
}
type OpenRequest struct {
	Protocol Protocol
	PlanID   string
	Viewer   *core.Viewer
	Device   core.Device
}
type Session struct {
	StaticRead    bool   `json:"-"`
	Purpose       string // preview grants never report library progress
	ID, MediaPath string
	Protocol      Protocol
	ViewerID      int64
	// ClientSessionID is a non-secret protocol installation/session identifier.
	ClientSessionID        string
	Device                 core.Device
	Item                   core.RatingKey
	Channel                string
	Multiview              *MultiviewTarget
	LiveQualityUnavailable bool `json:"-"` // the live source cannot be retuned at another quality
	Media                  *core.MediaInfo
	StartedAt              time.Time
	Capabilities           *SessionCapabilities
	// PlayMethod is the broker's live delivery decision for this session:
	// "DirectPlay", "DirectStream" (remux) or "Transcode". Empty when the
	// session is idle, live, or restored on another cluster node.
	PlayMethod string
}

// SessionCapabilities are declared by an authenticated device on one surface.
// URL fields are metadata and must never be fetched by the broker.
type SessionCapabilities struct {
	PlayableMediaTypes           []string
	SupportedCommands            []string
	SupportsMediaControl         *bool
	SupportsPersistentIdentifier *bool
	SupportsRemoteControl        *bool
	DeviceProfile                json.RawMessage
	AppStoreURL                  string
	IconURL                      string
}

// ValidClientThroughput checks a measured client download rate in bits/s.
func ValidClientThroughput(bps float64) bool { return core.ValidClientThroughput(bps) }

type Timeline struct {
	// SuppressWatch keeps session activity and stop handling for a report the
	// frontend has rejected as watch progress.
	SuppressWatch bool               `json:"suppressWatch,omitempty"`
	AudioShaping  *AudioShapingState `json:"audioShaping,omitempty"`
	DecoderError  bool               `json:"decoderError,omitempty"`
	// StartupStalled is set by the Plex start guard after delivery with no
	// playhead movement. A provisional "playing" report can precede it.
	StartupStalled bool `json:"startupStalled,omitempty"`
	SourceError    bool `json:"sourceError,omitempty"`
	// Started marks an explicit player start, including item-only reports.
	Started bool `json:"started,omitempty"`
	// UserAction marks an explicit viewer control command (play, pause, seek, or stop)
	// as opposed to a periodic progress/timeline heartbeat.
	UserAction bool `json:"userAction,omitempty"`
	// ThroughputBps is optional client download telemetry in bits/s.
	ThroughputBps float64 `json:"throughputBps,omitempty"`
	// Observed track indices are presence-aware client telemetry, not proof of
	// manual intent. In particular Jellyfin Web emits ordinary timeupdate events.
	AudioStreamIndex, SubtitleStreamIndex *int
	// AllowStaleTrackIndices marks routine telemetry whose indices may
	// describe a previous source or an unset track.
	AllowStaleTrackIndices bool `json:"allowStaleTrackIndices,omitempty"`

	// PlaybackID may be empty for clients that do not send one. The broker
	// preserves its no-ID supersession semantics.
	PlaybackID string
	// MediaSourceHandle identifies a specific source in an item-only report.
	MediaSourceHandle string
	DefaultSource     bool
	ClientSessionID   string
	// Sequence is optional; zero preserves the legacy unordered behavior.
	Sequence           uint64
	Position, Duration time.Duration
	State              string
}

type CommandKind string

const (
	CommandStop        CommandKind = "stop"
	CommandPause       CommandKind = "pause"
	CommandUnpause     CommandKind = "unpause"
	CommandSeek        CommandKind = "seek"
	CommandSetAudio    CommandKind = "setAudio"
	CommandSetSubtitle CommandKind = "setSubtitle"
	CommandMessage     CommandKind = "message"
)

type Command struct {
	Kind        CommandKind
	Position    time.Duration
	StreamIndex int
	Message     string
	// Sticky asks the app to keep a message up until it is dismissed (a
	// stop's reason). Otherwise apps that can show it briefly, like
	// Jellyfin Web's toast, do so without covering the picture.
	Sticky              bool
	ControllerSessionID string
}

// EventCause identifies the committed mutation behind an invalidation.
type EventCause uint8

const (
	EventCauseAvailable EventCause = iota + 1
	EventCauseUnavailable
	EventCauseWatched
	EventCauseUnwatched
	EventCauseFavorite
	EventCauseWatchlist
	EventCauseNotInterested
	EventCauseItemUpdated
)

// DetailMediaObserver notifies a viewer that the media facts of an open item changed.
type DetailMediaObserver interface {
	NotifyDetailMedia(RatingKey, MediaType, string, int64)
}

type Event struct {
	Type     string
	Cause    EventCause
	ViewerID int64
	// ActorViewerID is set from the authenticated actor for SessionCommand;
	// zero denotes a system-originated stop without an authenticated actor.
	ActorViewerID int64
	Item          core.RatingKey
	SessionID     string
	// PlaybackID identifies the underlying Vela playback or tune. It is
	// independent of the public SessionID and carries no media authorization.
	PlaybackID string `json:",omitempty"`
	// SubjectKind and SubjectID identify non-title user data such as a
	// favorite person, collection or channel. Item remains the title key.
	SubjectKind     string
	SubjectID       string
	OriginProtocol  Protocol
	OriginSessionID string
	OriginClientID  string
	Command         *Command
	TargetProtocol  Protocol
	TargetDeviceID  string
	Session         *Session
	Timeline        *Timeline

	RowIDs []string // shelves whose contents changed
}

// TrickplayOffer is sprite geometry and coverage state for one generated width.
// Width and Height are one thumbnail in pixels. Columns and Rows are the
// grid inside each sheet. Interval is the time between thumbnails.
type TrickplayOffer struct {
	Width, Height    int
	Columns, Rows    int
	Count            int
	Interval         time.Duration
	Bandwidth        int
	CoverageUntil    time.Duration
	Slots            []byte // see core.TrickplayState
	OnDemand         bool   // reading a sheet has its missing thumbnails made
	Revision         uint64
	Generating       bool
	SourceRevision   string // internal identity of the offered playback source
	SheetFingerprint string // internal validator for one sheet’s cells
	// Failed suppresses a speculative pre-play offer for an active source.
	// It is only set on an absent offer.
	Failed bool
}

// SheetCount returns the number of sheets in the advertised preview grid.
func (o TrickplayOffer) SheetCount() int {
	return core.NewTrickplayGrid(o.Count, o.Columns, o.Rows).SheetCount
}

// TrickplaySheetResult is one rendered or revalidated trickplay sheet.
type TrickplaySheetResult struct {
	Body        []byte
	Offer       TrickplayOffer
	Fallback    bool
	NotModified bool
}

// TrickplayCacheKey binds preview work to the selected item, release and
// opened source member. The identity stays owned by core.
func TrickplayCacheKey(s *PlaySession) string { return core.TrickplayCacheKey(s) }

// TrickplayCanceler is the optional capability that cancels preview work
// for a trickplay cache key.
type TrickplayCanceler interface{ CancelTrickplay(string) }

// TrickplayTiles serves preview sheets for an item the viewer may play.
// The broker owns release identity and generation. An absent offer with
// Failed set must not be replaced by a speculative pre-play offer.
type TrickplayTiles interface {
	TrickplayOffer(context.Context, SessionAccess, core.RatingKey) (TrickplayOffer, bool)
	TrickplaySheet(context.Context, SessionAccess, core.RatingKey, int) ([]byte, error)
}

// SessionTrickplay serves read-only trickplay metadata and JPEG sheets bound
// strictly to one owning playback session. Reading a sheet asks for the
// thumbnails it lacks when the offer says OnDemand, unless made is set: then it
// has only what is there and costs the title's source nothing. slot is the
// place somebody points at, which is made first, or -1.
type SessionTrickplay interface {
	SessionTrickplayOffer(ctx context.Context, access SessionAccess, sessionID string) (TrickplayOffer, error)
	SessionTrickplaySheet(ctx context.Context, access SessionAccess, sessionID string, width, index int, made bool, slot int, unchanged func(TrickplayOffer) bool) (TrickplaySheetResult, error)
}

// SessionAccess binds client operations to an authenticated viewer and surface.
// Owner requests owner scope; it is not proof of authorization. The broker
// verifies the authenticated viewer is an active owner.
type SessionAccess struct {
	Viewer   *core.Viewer
	Device   core.Device
	Protocol Protocol
	Owner    bool
	// Item scopes playback control when a client can reuse its session ID.
	Item RatingKey
	// DecisionStop identifies the binding matched by an explicit client
	// stop. Generic session retirement leaves it unset.
	DecisionStop *StoppedDecisionSource
	// VisibleOnly restricts Sessions() to actively playing or explicitly
	// paused sessions (for activity/device lists), hiding freshly opened
	// Starting sessions before their first media byte.
	VisibleOnly bool
}

// StoppedDecisionSource identifies a prepared source when the client stops it.
type StoppedDecisionSource struct {
	PlaybackID string
	SourceID   string
}

// ScopedMedia serves a stream only to the authenticated device that owns it.
// The scoped URL's grant and current playback policy are also checked.
type ScopedMedia interface {
	ServeMediaAccess(http.ResponseWriter, *http.Request, SessionAccess)
}

// Owner requests owner scope; the subscriber must verify active owner status.
type EventScope struct {
	Viewer *core.Viewer
	Owner  bool
	// VelaPlaybackOnly selects Vela lifecycle events for Now Playing.
	VelaPlaybackOnly bool
	// CommandsOnly keeps unrelated events out of a playback control socket.
	CommandsOnly bool
	// EchoDeviceID suppresses user-data echoes from this device for this viewer.
	// It does not subscribe the device to playback commands.
	EchoDeviceID string
	// Protocol identifies the surface for echo suppression and command delivery.
	Protocol Protocol
	// SessionID selects the authenticated client session for targeted commands.
	SessionID string
	// Device binds a socket before a playback session exists and remains valid
	// when this authenticated device's current session changes.
	Device core.Device
}

// VelaMasterLadder describes the variants published by the adaptive Vela master.
type VelaMasterLadder interface {
	VelaMasterRungs(id string, hs HLSSession, query url.Values) []HLSRung
}

// Sessions owns playback across protocols. Open revalidates the broker-owned
// plan, protocol, viewer, device and admission; estimated plans cannot be opened.
// MediaPath is scoped and unguessable and never contains account credentials.
type Sessions interface {
	Plan(context.Context, PlanRequest) (PlayPlan, error)
	Open(context.Context, OpenRequest) (Session, error)
	// StartStream revalidates access to the session and returns its scoped URL.
	StartStream(context.Context, SessionAccess, string, StreamRequest) (string, error)
	// SubtitleURL returns a scoped URL for a subtitle stream index and format.
	SubtitleURL(context.Context, SessionAccess, string, int, string) (string, error)
	// Markers returns source-bound ranges for the authorized playback session.
	Markers(context.Context, SessionAccess, string) (SessionMarkers, error)
	// ServeMedia authorizes the scoped grant and serves direct, HLS or DASH data.
	ServeMedia(http.ResponseWriter, *http.Request)
	// KeepAlive renews activity for an existing authorized session without changing playback or cancelling a stop.
	KeepAlive(context.Context, SessionAccess, string) error
	Report(context.Context, SessionAccess, string, Timeline) error
	Stop(context.Context, SessionAccess, string) error
	Command(context.Context, *core.Viewer, string, Command) error
	UpdateCapabilities(context.Context, SessionAccess, SessionCapabilities) error
	Capabilities(context.Context, SessionAccess) (SessionCapabilities, error)
	Sessions(context.Context, SessionAccess) ([]Session, error)
	Recover(context.Context, string, string, time.Duration) error
	TranscodeFor(context.Context, string) (core.HLSSession, bool)
	TrickplayAvailable(string) bool
	TrickplayBIF(string) ([]byte, bool)
	TrickplayFrame(string, time.Duration) ([]byte, bool)
	CancelTrickplay(string)
	// Events includes events from all cluster nodes, filters by viewer unless owner access is authorized, and ends on cancellation.
	Events(context.Context, EventScope) (<-chan Event, error)
}

// ItemProgress records a Jellyfin or Emby timeline when the client play
// session is not one the broker opened. Infuse generates PlaySessionId and
// still reports the item and its file-shaped MediaSourceId.
type ItemProgress interface {
	ReportItemProgress(context.Context, SessionAccess, core.RatingKey, Timeline) error
}

// PlaybackSourceKeyer reports the resolved source identity for a playback session.
type PlaybackSourceKeyer interface {
	SourceKey(playID string) string
}

// PlaybackSourceReader opens a session's current source for direct reads;
// release ends the hold. A subtitle extraction uses it to read an indexed
// text track line by line instead of the whole file.
type PlaybackSourceReader interface {
	SourceReader(playID string) (src io.ReaderAt, size int64, release func(), ok bool)
}

// SoftSubtitleServer serves soft ASS subtitles directly from an active HLS remux session.
type SoftSubtitleServer interface {
	ServeSoftSubtitle(http.ResponseWriter, *http.Request, int) bool
}

// RowReceiptIssuer issues row-only receipts for server-owned, delivered snapshots.
// It rechecks current policy without composing Home again.
type RowReceiptIssuer interface {
	IssueRowReceipts(context.Context, RowRequest, []Row) ([]Row, error)
}

// DeliveredRowReceiptIssuer records a server-observed exposure and issues the
// private receipts the surface uses for later play attribution. Rows returned
// with a recording error still have valid play receipts. ErrNotAvailable with
// no rows lets the caller use the regular receipt and impression flow.
type DeliveredRowReceiptIssuer interface {
	IssueDeliveredRowReceipts(context.Context, RowRequest, []Row) ([]Row, error)
}

// NamedFacetLookup probes one exact facet name without listing facet values.
type NamedFacetLookup interface {
	LookupNamedFacet(context.Context, *Viewer, string, string, string) (FacetValue, error)
}

// FilterFacetReader supplies bounded indexed filter values without a title walk.
type FilterFacetReader interface {
	FilterFacets(context.Context, *Viewer, Device, string, string) ([]FacetValue, error)
}

// TitleSetFilterReader applies indexed catalogue filters to the authorized keys
// of a materialized row. Callers retain responsibility for row order and access.
type TitleSetFilterReader interface {
	MatchTitleSet(context.Context, *Viewer, []RatingKey, Filter) (map[RatingKey]bool, error)
	TitleSetFacets(context.Context, *Viewer, []RatingKey, string) ([]FacetValue, error)
	TitleSetPersonKey(context.Context, string) (int64, error)
}

// StreamDecisionReader returns the admitted decision after an authorized restart.
type StreamDecisionReader interface {
	StreamDecision(context.Context, SessionAccess, string) (core.Decision, error)
}

// RunningPartReader lets an app go on reading an original file by the answers its play
// keeps, without a look for its title and its session at every range.
type RunningPartReader interface {
	RunningPart(id, source string) *KeptAnswers
	// KeepPart gives a play that keeps nothing yet the answers of its first read.
	KeepPart(id, source string, kept *KeptAnswers)
	PartRefusal(ctx context.Context, viewer *Viewer, id, source string, remote bool) error
}

// OriginalRangeReader associates a direct byte-range read with its broker session.
type OriginalRangeReader interface {
	OriginalRange(ctx context.Context, access SessionAccess, sessionID, releaseID, revision string) core.OriginalRange
}

func WithOriginalRange(ctx context.Context, request core.OriginalRange) context.Context {
	return core.WithOriginalRange(ctx, request)
}

// OriginalPlaybackReader exposes a range-triggered original replacement or a
// terminal loss to session-aware clients.
type OriginalPlaybackReader interface {
	OriginalPlaybackState(context.Context, SessionAccess, string) (OriginalPlaybackState, error)
}

type OriginalPlaybackState struct {
	Unavailable                      bool
	Revision, URL, ReleaseID, Origin string
	ReleaseName                      string
	Media                            core.MediaInfo
	Decision                         core.Decision
	Position                         time.Duration
}

// PlayingReleaseReader reports the release a session is reading now, after
// any in-session failover. It reads live session state only; it never
// resolves or searches.
type PlayingReleaseReader interface {
	PlayingRelease(context.Context, SessionAccess, string) (PlayingReleaseState, error)
}

type PlayingReleaseState struct {
	Release      core.Release
	Media        core.MediaInfo
	ReleaseName  string
	SourceOrigin string
}

// QualitySessions offers lazy variants of the pinned file using the broker ladder.
// Preparation returns only after a real media segment has been published.
type QualitySessions interface {
	ProactiveFallbackAvailable() bool
	QualityRungs(context.Context, SessionAccess, string) ([]HLSRung, error)
	PrepareQuality(context.Context, SessionAccess, string, string, time.Duration) (string, time.Duration, error)
}

// VideoTranscodingPolicy reports the owner's per-viewer "No video
// transcoding" switch, so a frontend can offer only rungs and releases that
// play without re-encoding video for that viewer.
type VideoTranscodingPolicy interface {
	VideoTranscodingDisabled(*User) bool
}

// PosterGenerationSource reports the poster presentation generation, which
// advances each time the owner saves poster settings so apps refetch posters.
type PosterGenerationSource interface {
	PosterGeneration() uint64
}

type NeutralImpression = core.NeutralImpression

// DeliveredRowRecorder is used by server adapters for native clients that
// cannot report row impressions. Only entries actually sent belong here.
type DeliveredRowRecorder interface {
	RecordDeliveredRows(*Viewer, []NeutralImpression)
}

// BackgroundSubtitlePick identifies downloads whose shared worker owns their lifetime.
type BackgroundSubtitlePick interface {
	BackgroundSubtitlePick(id int64) bool
}

const (
	TrickplayCoarseInterval  = core.TrickplayCoarseInterval
	TrickplayMaxJPEGBytes    = core.TrickplayMaxJPEGBytes
	TrickplayMaxDuration     = core.TrickplayMaxDuration
	TrickplayDefaultInterval = core.TrickplayDefaultInterval
	TrickplayDefaultWidth    = core.TrickplayDefaultWidth
	TrickplayRows            = 2
	TrickplayColumns         = 5
	FindroidTrickplayColumns = 10
	FindroidTrickplayRows    = 10
)

// DescribeTrickplay gives clients a sheet shape before any JPEG has arrived.
func DescribeTrickplay(duration, interval time.Duration, width int) (TrickplayOffer, bool) {
	count := core.TrickplayCellCount(duration, interval)
	if count == 0 || width <= 0 {
		return TrickplayOffer{}, false
	}
	return TrickplayOffer{
		Width: width, Height: core.TrickplayPreviewHeight,
		Columns: TrickplayColumns, Rows: TrickplayRows,
		Count: count, Interval: interval,
	}, true
}

// FindroidSheetOffer keeps the full timestamp grid but packs more cells per
// response. Findroid 1.2 fetches and crops every sheet before showing any image.
func FindroidSheetOffer(offer TrickplayOffer) TrickplayOffer {
	offer.Columns, offer.Rows = FindroidTrickplayColumns, FindroidTrickplayRows
	offer.Height = core.TrickplayPreviewHeight
	return offer
}

// SourceTrickplay uses a part's already authorized playback source.
type SourceTrickplay interface {
	SourceTrickplay(context.Context, *PlaySession, bool, *time.Duration) bool
}

// SourceStoredTrickplay opens the complete preview index already stored for a
// part's authorized local source. Without a file or an error, the part has none
// and keeps Ether's own index until playback ends.
type SourceStoredTrickplay interface {
	SourceStoredTrickplay(*PlaySession) (*os.File, error)
}

// ItemTrickplayBIF serves the provider’s coarse index for the authorized playing
// item, at the single width used to generate that index.
type ItemTrickplayBIF interface {
	ItemTrickplayBIF(context.Context, SessionAccess, RatingKey) ([]byte, error)
	ItemTrickplayFrame(context.Context, SessionAccess, RatingKey, time.Duration) ([]byte, error)
}

// MusicParentGroup contains alternative parents or credited people for one
// filter dimension. An item must match at least one member of every group.
type MusicParentGroup struct {
	Keys      []core.RatingKey
	PersonIDs []int64
	Recursive bool
}

// MusicParentReader pages a stored music scope without projecting the full
// matching subtree. Implementations can decline scopes that include virtual
// children or policies the indexed reader cannot apply.
type MusicParentReader interface {
	MusicParentItems(context.Context, *Viewer, Device, string, []MusicParentGroup, ItemQuery) (Page, bool, error)
}

// StoredSpokenChildrenReader loads viewer-visible tracks for a batch of audiobooks.
type StoredSpokenChildrenReader interface {
	StoredSpokenChildren(context.Context, *Viewer, []RatingKey) (map[RatingKey]StoredSpokenBook, error)
}

// StoredSpokenBook contains the stored album identity and its viewer-visible tracks.
type StoredSpokenBook struct {
	Title  Title
	Tracks []Title
}
