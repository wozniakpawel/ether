package frontend

import (
	"context"
	"time"
)

// StoredTitleLookup reads local metadata without remote discovery. Callers
// must apply their own authorization before exposing the returned title.
type StoredTitleLookup interface {
	StoredTitle(context.Context, RatingKey) (*Title, error)
}

// AvailabilitySource is the optional capability reporting whether a title
// is currently available, and whether that answer is known.
type AvailabilitySource interface {
	Available(context.Context, RatingKey) (bool, bool)
}

// SearchCacheRefiller is the optional capability that refills a title's
// search cache in the background; the channel closes when it finishes.
type SearchCacheRefiller interface {
	RefillSearchCache(*Title) <-chan struct{}
}

// CatalogSchedule is the optional capability listing a show's scheduled
// episodes. Catalogue methods remain released-only; this interface never
// authorizes playback.
type CatalogSchedule interface {
	ScheduledEpisodes(context.Context, RatingKey) ([]Title, error)
}

// GatedEpisodeCatalog identifies aired episodes that can be shown as metadata
// while they wait for release evidence. Callers still authorize the viewer.
type GatedEpisodeCatalog interface {
	GatedEpisodes(context.Context, []Title) []Title
}

// CachedTitleSource is the optional capability reading titles already in
// the local cache, without discovery.
type CachedTitleSource interface {
	CachedTitles(context.Context, []RatingKey) ([]Title, error)
}

// StoredTitlePreloader warms stored titles into the local title cache in one batch.
type StoredTitlePreloader interface {
	PreloadStored(context.Context, []RatingKey)
}

// StoredTitleKeys tells which titles are stored, under their own key or that of
// the title they were merged into. It reads nothing else of them.
type StoredTitleKeys interface {
	StoredTitleKeys(context.Context, []RatingKey) (map[RatingKey]bool, error)
}

// CachedTitleReader reads one mirrored title without triggering a provider refresh.
type CachedTitleReader interface {
	CachedGet(context.Context, RatingKey) (*Title, error)
}

// CachedTitleBatchReader reads mirrored titles in bulk without provider refresh.
type CachedTitleBatchReader interface {
	CachedGetMany(context.Context, []RatingKey) (map[RatingKey]Title, error)
}

// StoredHistoryTitleReader reads local titles for a history window in batch.
// Callers must apply viewer policy before exposing the returned titles.
type StoredHistoryTitleReader interface {
	StoredHistoryTitles(context.Context, []RatingKey) ([]Title, error)
}

// RankedHistoryTitleReader resolves a ranked history window in one batch using
// the catalogue's normal refresh and visibility rules, preserving input order
// for titles it returns. Callers still apply viewer policy before exposing them.
type RankedHistoryTitleReader interface {
	RankedHistoryTitles(context.Context, []RatingKey) []Title
}

// StoredHistoryTitles reads a history window without discovery or persistent
// writes. The second result reports whether the catalogue supports the read.
func (h Host) StoredHistoryTitles(ctx context.Context, keys []RatingKey) ([]Title, bool, error) {
	if h.Experience == nil {
		return nil, false, nil
	}
	reader, ok := h.Experience.CatalogSource().(StoredHistoryTitleReader)
	if !ok {
		return nil, false, nil
	}
	titles, err := reader.StoredHistoryTitles(ctx, keys)
	return titles, true, err
}

// ContinueEpisodesCatalog resolves the next continue-watching episode per show in batch.
type ContinueEpisodesCatalog interface {
	ContinueEpisodes(context.Context, []RatingKey) (map[RatingKey]*Title, error)
}

// ProgressSeriesMembershipCatalog prepares library membership for a batch of
// shows in progress while preserving the caller's visibility policy.
type ProgressSeriesMembershipCatalog interface {
	WithProgressSeriesMembership(context.Context, []RatingKey) context.Context
}

// HomeGroupEpisodeCatalog reads the episodes used to group shows on home pages.
type HomeGroupEpisodeCatalog interface {
	HomeGroupEpisodes(context.Context, []RatingKey) (map[RatingKey][]Title, error)
}

// HomeContinueEpisodeCatalog also reads the stored episode pages used for next-up selection.
type HomeContinueEpisodeCatalog interface {
	HomeGroupEpisodeCatalog
	StoredGrandchildren(context.Context, []RatingKey) (map[RatingKey][]Title, error)
}

// ArtworkPersistenceCatalog reports whether computed artwork palettes may be persisted for a key.
type ArtworkPersistenceCatalog interface {
	PersistsArtwork(context.Context, RatingKey) bool
}

// RowFactsLoader populates stored row-level facts on a slice of titles.
type RowFactsLoader interface {
	LoadRowFacts(context.Context, []Title) []Title
}

// ScopedSearchVisibilityCatalog reports whether a search hit passes catalogue
// search visibility rules within ctx's viewer and library scope.
type ScopedSearchVisibilityCatalog interface {
	SearchVisibleInScope(context.Context, *Title) bool
}

// LibraryDiscoveryVisibilityCatalog reports whether a title passes catalogue
// discovery visibility rules within a library's browse filter.
type LibraryDiscoveryVisibilityCatalog interface {
	DiscoveryVisibleForLibrary(Filter, *User, *Title) bool
}

// SearchListDetailsCatalog enriches search results with list-level details in batch.
type SearchListDetailsCatalog interface {
	SearchListDetails(context.Context, []Title) ([]Title, error)
}

// SearchShowCountsCatalog lets one search response complete the aired counts
// of shows drawn from several catalogue projections in a single read.
type SearchShowCountsCatalog interface {
	DeferSearchShowCounts(context.Context) (context.Context, func([]Title) error)
}

// SearchLeafFactsCatalog prepares shared facts for child reads across a batch
// of search results. Callers pass the returned context to their child readers.
type SearchLeafFactsCatalog interface {
	PrepareSearchLeafFacts(context.Context, []RatingKey) context.Context
}

// LocalSearchMembershipCatalog finds indexed title matches in the requested
// local catalogue sources. Callers must apply viewer and library policy
// before exposing the titles.
type LocalSearchMembershipCatalog interface {
	LocalSearchMemberships(context.Context, string, []string, int) (map[string]map[RatingKey]float64, error)
}

// LocalFileAddedTimesCatalog reads file-added timestamps for title keys
// within the requested local library.
type LocalFileAddedTimesCatalog interface {
	LocalFileAddedTimes(context.Context, LibraryID, []RatingKey) (map[RatingKey]int64, error)
}

// OwnedShowEpisodeKeysCatalog loads each show's owned episode keys grouped by
// season for a single local-folder or Arr library source in one batched query.
type OwnedShowEpisodeKeysCatalog interface {
	OwnedShowEpisodeKeys(context.Context, string, []RatingKey) (map[RatingKey]map[int][]RatingKey, error)
}

// PeopleTitlesCatalog resolves titles credited to people matching query for a viewer.
type PeopleTitlesCatalog interface {
	PeopleTitles(context.Context, *User, string, int) ([]Title, error)
}

// SQLAvailabilityCatalog reports whether browse queries apply availability filtering in SQL.
type SQLAvailabilityCatalog interface {
	BrowseAvailabilityInSQL() bool
}

// SQLPlaylistBrowseCatalog reports whether smart playlist browse queries execute in SQL.
type SQLPlaylistBrowseCatalog interface {
	BrowsePlaylistInSQL() bool
}

// OnDeckPageCatalog pages on-deck items directly from the catalogue store.
type OnDeckPageCatalog interface {
	OnDeckPageSince(context.Context, int64, int, int, Filter, bool, time.Time) (WatchPage, error)
}

// RecentPageCatalog pages recently added items directly from the catalogue store.
type RecentPageCatalog interface {
	RecentPage(context.Context, BrowseQuery, []MediaType) (Page, error)
}

// UndatedSearchHitCatalog reports whether a key corresponds to an undated search hit.
type UndatedSearchHitCatalog interface {
	UndatedSearchHit(context.Context, RatingKey) bool
}

// TitleOpenabilityCatalog reports whether a title's stored facts allow opening it.
type TitleOpenabilityCatalog interface {
	TitleOpenable(*Title) bool
}

// PlaybackPinsCatalog reports whether a title has an owner-selected release.
type PlaybackPinsCatalog interface {
	HasPlaybackPin(RatingKey) bool
}

// VisibilityRowsCatalog reads mirrored visibility rows with requested facts in one batch.
type VisibilityRowsCatalog interface {
	CachedVisibilityRows(context.Context, []RatingKey, TitleFacts) (map[RatingKey]Title, error)
}

// ShowParentResolver resolves parent show titles for episodes/seasons in batch.
type ShowParentResolver interface {
	ResolveShowParents(context.Context, []RatingKey) (map[RatingKey]Title, error)
}

type StoredShowParentResolver interface {
	ResolveStoredShowParents(context.Context, []RatingKey) (map[RatingKey]Title, error)
}

// SupportVisibilityCatalog reads a title and its visibility diagnostic state for support capture.
type SupportVisibilityCatalog interface {
	SupportVisibility(context.Context, RatingKey) (*Title, string, error)
}

// HomeRowLayoutGate reports whether a home row is enabled for a viewer's layout.
type HomeRowLayoutGate interface {
	HomeRowEnabled(context.Context, *User, HubContext, string) bool
}

// LiveDiscoveryGate reports whether the Live TV provider can show On Now.
type LiveDiscoveryGate interface {
	LiveDiscoveryEnabled(context.Context, *User, HubContext) bool
}

// LegacyLiveHomeGate reports whether the original On Now row is configured on Home.
type LegacyLiveHomeGate interface {
	LegacyLiveHomeEnabled(context.Context, *User, HubContext) bool
}

// HomeRowPositionReader reports the saved position of an active pinned Home row.
type HomeRowPositionReader interface {
	HomeRowPinnedPosition(context.Context, *User, HubContext, string) int
}

// PlaylistHeaderLister lists playlist headers without loading item membership.
type PlaylistHeaderLister interface {
	ListHeaders(context.Context, int64) ([]Playlist, error)
}

// PlaylistMemberLoader fills already-selected playlist headers in one batch.
type PlaylistMemberLoader interface {
	LoadPlaylistMembers(context.Context, int64, []Playlist) ([]Playlist, error)
}

// ProviderIDKeyReader resolves stored provider identifiers to title keys.
type ProviderIDKeyReader interface {
	KeysByProviderID(context.Context, string, string, []MediaType) ([]RatingKey, error)
}

// YearFacetCatalog reads year and decade labels in descending order without title counts.
type YearFacetCatalog interface {
	YearFacets(context.Context, Filter, string) ([]FacetValue, error)
}

// LeafPageCatalog pages descendant episodes when the stored hierarchy is complete.
type LeafPageCatalog interface {
	LeafPage(context.Context, Title, Filter, int, int) (Page, bool, error)
}

// SessionTitleCatalog reads stored playback metadata, including locally owned titles, in one batch.
type SessionTitleCatalog interface {
	SessionTitles(context.Context, []RatingKey) (map[RatingKey]Title, error)
}

// StaticMoviePlaylistPageCatalog pages eligible static movie playlists and includes their runtime aggregate.
type StaticMoviePlaylistPageCatalog interface {
	StaticMoviePlaylistPage(context.Context, int64, RatingKey, Filter, int, int) (Page, bool, error)
}

// PlaylistHeaderReader reads one playlist header without loading its members.
type PlaylistHeaderReader interface {
	GetHeader(context.Context, int64, RatingKey) (*Playlist, error)
}
