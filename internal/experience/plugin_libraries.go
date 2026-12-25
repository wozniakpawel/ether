package experience

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/state"
)

// PluginBrowsePage is one keyset-paged window of projected plugin items.
type PluginBrowsePage struct {
	Items      []core.Title
	Total      int
	TotalExact bool
	NextCursor string
	Retained   bool
}

// PluginItemView is a projected plugin item with its owning library, raw art
// references and playability flag.
type PluginItemView struct {
	Library      core.Library
	Title        core.Title
	Images       []frontend.Image
	Chapters     []core.Chapter
	Playable     bool
	SkipContinue bool
	Unavailable  *core.ItemUnavailable
}

func (s *Service) queueOwnerLibraryOpen(ctx context.Context, viewer *core.User, lib core.Library) {
	if !frontend.IsPluginLibraryOpen(ctx) || viewer == nil || !viewer.IsOwner || lib.Source != core.LibraryPlugin || s.pluginTitlesHidden(viewer) {
		return
	}
	if opener, ok := s.d.PluginLibraries.(interface {
		QueueLibraryOpen(context.Context, core.Library)
	}); ok {
		opener.QueueLibraryOpen(ctx, lib)
	}
}

// PluginLibraries supplies unified library metadata (builtin, filter, and
// plugin) and store-backed plugin item operations to Service without coupling
// package experience to plugins, pluginitems, or libraries.
type PluginLibraries interface {
	Libraries(ctx context.Context) ([]core.Library, error)
	Library(ctx context.Context, id core.LibraryID) (core.Library, error)
	IsPluginLibraryActive(ctx context.Context, lib core.Library) bool
	RootMediaType(ctx context.Context, lib core.Library) core.MediaType
	Count(ctx context.Context, lib core.Library) (int, error)
	Browse(ctx context.Context, lib core.Library, q frontend.ItemQuery, cursor string, limit int) (PluginBrowsePage, error)
	Item(ctx context.Context, key core.RatingKey) (PluginItemView, error)
	ItemsMany(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]PluginItemView, error)
	Children(ctx context.Context, parent core.RatingKey, recursive bool, cursor string, limit int) (PluginBrowsePage, error)
	Ancestors(ctx context.Context, key core.RatingKey) ([]core.Title, core.Library, error)
	Facets(ctx context.Context, lib core.Library, facet string) ([]core.FacetValue, error)
	Search(ctx context.Context, lib core.Library, query string, q frontend.ItemQuery, limit int) ([]core.Title, error)
	// MemberOf reports whether key is a shared member of a collection
	// library's collection. It is one indexed read, never a walk.
	MemberOf(ctx context.Context, lib core.Library, key core.RatingKey) (bool, error)
}

// PluginPlaylistChildrenLibraries walks stored descendants in playlist order.
// The visitor returns remaining entry capacity after applying viewer access.
// The scan budget counts traversed rows, including containers and skipped leaves.
type PluginPlaylistChildrenLibraries interface {
	VisitPlaylistChildren(ctx context.Context, parent core.RatingKey, recursive bool, scanLimit, remaining int, visit func([]PluginItemView) (int, error)) (scanned int, err error)
}

// PluginBatchBrowseLibraries is an optional capability for plugin library
// adapters that execute multiple SQL-ready browse queries for one library
// together (sharing kind/tally reads, shelf ref queries, and item hydration).
type PluginBatchBrowseLibraries interface {
	BrowseBatch(ctx context.Context, lib core.Library, queries []frontend.ItemQuery) ([]PluginBrowsePage, error)
}

// PluginShelf is one resolved manifest-declared Recommended shelf for a plugin library.
type PluginShelf struct {
	Key       string
	Label     string
	Level     string
	Sort      core.SortOrder
	Direction string // "desc" (default) or "asc"
	Filters   map[string][]string
	TabFilter *core.TabFilter
	// Purpose and Layout are the shelf's declared row purpose
	// (recentContexts, liked) and default look (tracks, tiles, …).
	Purpose frontend.RowPurpose
	Layout  string
}

// PluginPresentation carries manifest-declared Vela library presentation metadata.
type PluginPresentation struct {
	Media        core.MediaClass
	Card         string
	DateDisplay  string
	Experience   string // declared library experience (empty: the class default)
	Tabs         []frontend.ViewTab
	Sorts        []string
	SortLabels   map[string]string
	Facets       []frontend.ViewFacet
	HiddenFacets map[string]bool // omitted from picker metadata but accepted by queries
	Shelves      []PluginShelf
	TabShelves   map[string][]PluginShelf // per-tab shelves keyed by recommended tab key
	KindLevels   []core.KindLevelView
	ListLevels   []string
	RootLevel    string                     // root hierarchy level key (index 0)
	LevelMedia   map[string]core.MediaClass // effective media class per declared level
	LevelParents map[string]string          // effective parent level key per non-root level
	LevelRoles   map[string]string          // declared semantic role per level (album, artist, playlist, track…)
}

// roleLevel returns the first declared level with a role.
func (p PluginPresentation) roleLevel(role string) string {
	for lvl, r := range p.LevelRoles {
		if r == role {
			return lvl
		}
	}
	return ""
}

// PluginFilteredChildrenLibraries is an optional extension of PluginLibraries
// that pushes child level and role filtering directly into the store query so
// filtered /children paging stays O(page).
type PluginFilteredChildrenLibraries interface {
	ChildrenFiltered(ctx context.Context, parent core.RatingKey, recursive bool, level, role, cursor string, limit int) (PluginBrowsePage, error)
}

// PluginQueryChildrenLibraries is an optional extension of PluginLibraries
// that pushes child level, role, and type filtering (Types, UnservedTypes,
// ExcludedTypes) directly into the store query so typed child listings (such
// as MusicArtist -> MusicAlbum or Video with Recursive=true) stay O(page)
// without walking or mixing unrelated branches.
type PluginQueryChildrenLibraries interface {
	ChildrenQuery(ctx context.Context, parent core.RatingKey, q frontend.ItemQuery, cursor string, limit int) (PluginBrowsePage, error)
}

type PluginChildrenSkipper interface {
	SkipChildren(ctx context.Context, parent core.RatingKey, q frontend.ItemQuery, cursor string, n int) (next string, skipped int, ok bool, err error)
}

// PluginFacetPerson is one distinct person entry for a plugin library's people tab.
type PluginFacetPerson struct {
	PersonID    int64
	Name        string
	Count       int
	HasThumb    bool
	SampleTitle *core.Title
}

// PluginFacetPeoplePage is one page of people for a plugin library's people tab.
type PluginFacetPeoplePage struct {
	Items []PluginFacetPerson
	Total int
	More  bool
}

// PluginSliceExpander is implemented by plugin library adapters that can
// trigger non-blocking background facet/person expansions on viewer browse.
type PluginSliceExpander interface {
	MaybeExpand(ctx context.Context, lib core.Library, q frontend.ItemQuery) bool
}

// PluginPresentationLibraries is implemented by plugin library adapters that
// expose card/tabs/sorts/facets presentation metadata, facet collections, and
// facet people tabs.
type PluginPresentationLibraries interface {
	Presentation(ctx context.Context, lib core.Library) (PluginPresentation, bool)
	FacetBuckets(ctx context.Context, lib core.Library, field string) ([]frontend.FacetBucket, error)
	FacetCollections(ctx context.Context, lib core.Library, field, order, query string, offset, limit int) (frontend.FacetCollectionPage, error)
	FacetPeople(ctx context.Context, lib core.Library, field, order, query string, offset, limit int) (PluginFacetPeoplePage, error)
}

// PluginLevelFacetLibraries is an optional extension of PluginLibraries /
// PluginPresentationLibraries supporting hierarchy-level-scoped facets, facet
// collections, and people lists.
type PluginLevelFacetLibraries interface {
	FacetsAtLevel(ctx context.Context, lib core.Library, level, facet string) ([]core.FacetValue, error)
	FacetBucketsAtLevel(ctx context.Context, lib core.Library, level, field string) ([]frontend.FacetBucket, error)
	FacetCollectionsAtLevel(ctx context.Context, lib core.Library, level, field, order, query string, offset, limit int) (frontend.FacetCollectionPage, error)
	FacetPeopleAtLevel(ctx context.Context, lib core.Library, level, field, order, query string, offset, limit int) (PluginFacetPeoplePage, error)
}

type catalogTabFacetReader interface {
	LibraryFacetCollections(context.Context, core.CatalogFacetCollectionsQuery) (core.CatalogFacetCollectionsPage, error)
	LibraryFacetPeople(context.Context, core.CatalogFacetPeopleQuery) (core.CatalogFacetPeoplePage, error)
}

var (
	_ frontend.LibraryFacetBuckets        = (*Service)(nil)
	_ frontend.LibraryFacetBucketsAtLevel = (*Service)(nil)
	_ frontend.LevelFacetReader           = (*Service)(nil)
	_ frontend.LevelFacetPager            = (*Service)(nil)
	_ frontend.LibraryFacetCollections    = (*Service)(nil)
	_ frontend.LibraryFacetPeople         = (*Service)(nil)
	_ frontend.PluginLibraryRowsReader    = (*Service)(nil)
)

const maxPluginCursorEntries = 512

// pluginCursorKey names one checkpoint: the keyset cursor that follows the
// first offset rows of the page scan a prefix identifies.
type pluginCursorKey struct {
	prefix string
	offset int
}

// pluginCursorCache holds keyset cursors by scan prefix and offset. It is
// bounded to maxPluginCursorEntries checkpoints, evicting the oldest first.
// offsets lists each prefix's cached offsets in ascending order so floor can
// find the nearest checkpoint at or below an offset.
type pluginCursorCache struct {
	mu      sync.Mutex
	order   []pluginCursorKey
	items   map[pluginCursorKey]string
	offsets map[string][]int
}

func newPluginCursorCache() *pluginCursorCache {
	return &pluginCursorCache{
		items:   make(map[pluginCursorKey]string),
		offsets: make(map[string][]int),
	}
}

// floor returns the cursor cached at the largest offset at or below offset for
// prefix, and that offset. ok is false when the prefix has no such checkpoint.
func (c *pluginCursorCache) floor(prefix string, offset int) (cursor string, at int, ok bool) {
	if c == nil {
		return "", 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	offs := c.offsets[prefix]
	i, _ := slices.BinarySearch(offs, offset+1) // first offset above the request
	if i == 0 {
		return "", 0, false
	}
	at = offs[i-1]
	return c.items[pluginCursorKey{prefix, at}], at, true
}

func (c *pluginCursorCache) put(prefix string, offset int, cursor string) {
	if c == nil || prefix == "" || cursor == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := pluginCursorKey{prefix, offset}
	if _, exists := c.items[key]; !exists {
		if len(c.order) >= maxPluginCursorEntries {
			evict := c.order[0]
			c.order = c.order[1:]
			delete(c.items, evict)
			c.dropOffset(evict)
		}
		c.order = append(c.order, key)
		offs := c.offsets[prefix]
		i, _ := slices.BinarySearch(offs, offset)
		c.offsets[prefix] = slices.Insert(offs, i, offset)
	}
	c.items[key] = cursor
}

// dropOffset removes key's offset from its prefix's list, and the list itself
// when it empties, so retired prefixes leave nothing behind.
func (c *pluginCursorCache) dropOffset(key pluginCursorKey) {
	offs := c.offsets[key.prefix]
	if i, found := slices.BinarySearch(offs, key.offset); found {
		offs = slices.Delete(offs, i, i+1)
	}
	if len(offs) == 0 {
		delete(c.offsets, key.prefix)
		return
	}
	c.offsets[key.prefix] = offs
}

func filterMediaType(lib core.Library) core.MediaType {
	if lib.MediaType == core.TypeHomeVideo {
		return ""
	}
	if lib.FolderOnly() || lib.Source == core.LibraryCatalog {
		return lib.MediaType
	}
	if lib.MediaType != "" {
		return lib.MediaType
	}
	return core.TypeMovie
}

func isZeroPresentations(p core.Presentations) bool {
	return !p.AdapterOnly && p.Vela == nil && p.Plex == nil && p.MediaBrowser == nil && p.Stremio == nil && p.Xtream == nil && p.Silo == nil
}

func (s *Service) publishedLibrary(ctx context.Context, lib core.Library) (core.MediaType, string, bool) {
	if lib.Hidden {
		return "", "", false
	}
	switch lib.Source {
	case core.LibraryBuiltin:
		mt := lib.MediaType
		if mt == "" {
			if lib.ID == core.LibraryShows {
				mt = core.TypeShow
			} else {
				mt = core.TypeMovie
			}
		}
		if isZeroPresentations(lib.Present) {
			return mt, s.builtinNative(mt), true
		}
		return s.presentLibrary(lib.Present, mt)
	case core.LibraryCatalog:
		mt, native, ok := s.presentLibrary(lib.Present, filterMediaType(lib))
		if ok && filterMediaType(lib) == "" {
			mt = ""
		}
		return mt, native, ok
	case core.LibraryCollection, core.LibraryPlugin:
		if !lib.IsPluginBacked() {
			return s.presentLibrary(lib.Present, filterMediaType(lib))
		}
		if s.d.PluginLibraries == nil || !s.d.PluginLibraries.IsPluginLibraryActive(ctx, lib) {
			return "", "", false
		}
		return s.presentLibrary(lib.Present, s.d.PluginLibraries.RootMediaType(ctx, lib))
	default:
		return "", "", false
	}
}

var defaultCatalogueSortIDs = []string{"title", "added", "released", "year", "rating", "duration", "popularity", "lastViewed"}

func libraryTabToView(tab core.LibraryTab) frontend.ViewTab {
	sortID := tab.Sort
	if sortID != "" && core.IsLastViewedSort(sortID) {
		sortID = string(core.SortLastViewed)
	}
	return frontend.ViewTab{
		ID:                tab.Key,
		Label:             tab.Label,
		Kind:              tab.Kind,
		Level:             tab.Level,
		Facet:             tab.Facet,
		Order:             tab.Order,
		Sort:              sortID,
		Direction:         tab.Direction,
		Card:              tab.EffectiveCard(),
		Layout:            tab.EffectiveLayout(),
		Search:            tab.EffectiveSearch(),
		SearchPlaceholder: tab.SearchPlaceholder,
		Filters:           tab.Filters.Clone(),
	}
}

func libraryTabsToViewTabs(tabs []core.LibraryTab, sorts []string, isCatalogue bool) []frontend.ViewTab {
	out := make([]frontend.ViewTab, 0, len(tabs))
	for _, tab := range tabs {
		if tab.Hidden {
			continue
		}
		vt := libraryTabToView(tab)
		switch tab.Kind {
		case core.TabCollections:
			if isCatalogue && vt.Facet != "" {
				if canon, ok := core.NormalizeCatalogueTabFacet(core.TabCollections, vt.Facet); ok {
					vt.Facet = canon
				}
			}
			if vt.Facet != "" {
				vt.Order = cmp.Or(vt.Order, "count")
				effSort := vt.Sort
				if effSort == "" {
					if slices.Contains(sorts, "released") {
						effSort = "released"
					} else if len(sorts) > 0 {
						effSort = sorts[0]
					} else {
						effSort = "server"
					}
				}
				effDir := vt.Direction
				if effDir == "" {
					switch {
					case effSort == "server", effSort == "title", effSort == "index", strings.HasPrefix(effSort, "field:"):
						effDir = "asc"
					default:
						effDir = "desc"
					}
				}
				vt.Sort = effSort
				vt.Direction = effDir
			}
		case core.TabPeople:
			if isCatalogue && vt.Facet != "" {
				if canon, ok := core.NormalizeCatalogueTabFacet(core.TabPeople, vt.Facet); ok {
					vt.Facet = canon
				}
			}
			if vt.Facet != "" {
				vt.Order = cmp.Or(vt.Order, "name")
			}
		}
		out = append(out, vt)
	}
	return out
}

// PublishedViews enumerates published libraries directly, without inventing a viewer.
func (s *Service) PublishedViews(ctx context.Context) ([]frontend.View, error) {
	if s.d.PluginLibraries == nil {
		return nil, nil
	}
	return s.storedViews(ctx, nil)
}

func (s *Service) storedViews(ctx context.Context, v *core.User) ([]frontend.View, error) {
	if v == nil || frontend.RequestMemoFrom(ctx) == nil || !reqmemo.Active(ctx) {
		return s.loadStoredViews(ctx, v)
	}
	views, err := reqmemo.Do(ctx, "experience:stored-views:"+strconv.FormatInt(v.ID, 10), func() ([]frontend.View, error) {
		return s.loadStoredViews(ctx, v)
	})
	// Search narrows this slice in place. Keep the request snapshot intact.
	return slices.Clone(views), err
}

func (s *Service) loadStoredViews(ctx context.Context, v *core.User) ([]frontend.View, error) {
	libs, err := reqmemo.Do(ctx, "experience:pluginlibs", func() ([]core.Library, error) {
		return s.d.PluginLibraries.Libraries(ctx)
	})
	if err != nil {
		return nil, err
	}
	out := make([]frontend.View, 0, len(libs))
	for _, lib := range libs {
		view, err := s.storedLibraryView(ctx, v, lib)
		if err != nil {
			return nil, err
		}
		if view.ID != "" {
			out = append(out, view)
		}
	}
	return out, nil
}

// View loads just the requested library, using the same publication, rating
// and presentation rules as the full library list.
func (s *Service) View(ctx context.Context, viewer *core.Viewer, id string) (frontend.View, error) {
	if s.d.PluginLibraries == nil {
		views, err := s.Views(ctx, viewer)
		if err != nil {
			return frontend.View{}, err
		}
		for _, view := range views {
			if view.ID == id {
				return view, nil
			}
		}
		return frontend.View{}, core.ErrNotFound
	}
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.View{}, err
	}
	key, err := strconv.ParseInt(id, 10, 64)
	if err != nil || key <= 0 || strconv.FormatInt(key, 10) != id || !v.AllowsLibrary(core.LibraryID(key)) {
		return frontend.View{}, core.ErrNotFound
	}
	lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(key))
	if err != nil {
		return frontend.View{}, err
	}
	view, err := s.storedLibraryView(ctx, v, lib)
	if err == nil && view.ID == "" {
		err = core.ErrNotFound
	}
	return view, err
}

func (s *Service) storedLibraryView(ctx context.Context, v *core.User, lib core.Library) (frontend.View, error) {
	if v != nil && !v.AllowsLibrary(lib.ID) {
		return frontend.View{}, nil
	}
	mt, native, ok := s.publishedLibrary(ctx, lib)
	if !ok {
		return frontend.View{}, nil
	}
	// Older personal-folder libraries were saved with the Movies
	// presentation. Their leaves are Video on MediaBrowser.
	if lib.MediaType == core.TypeHomeVideo && native == "movies" &&
		(s.d.Protocol == "jellyfin" || s.d.Protocol == "emby") {
		native = "homevideos"
	}
	if v != nil && v.MaxContentRating != "" {
		present, err := s.libraryHasRatedItems(ctx, v, lib, mt)
		if err != nil {
			return frontend.View{}, err
		}
		if !present {
			return frontend.View{}, nil
		}
	}
	revision := ""
	if !lib.UpdatedAt.IsZero() {
		revision = lib.UpdatedAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00")
	}
	view := frontend.View{
		Revision:           revision,
		ID:                 strconv.FormatInt(int64(lib.ID), 10),
		LibraryID:          lib.ID,
		GeneratedCatalogue: libraries.IsGeneratedCatalogue(lib),
		Name:               lib.Name,
		Type:               mt,
		Virtual:            true,
		KindKey:            lib.KindKey,
		PluginID:           lib.PluginID,
		Native:             native,
		Subset:             libraryIsRuleSubset(lib),
		TabsCustomized:     lib.TabsCustomized,
	}
	if lib.IsPluginBacked() {
		if pres, hasPres := s.d.PluginLibraries.(PluginPresentationLibraries); hasPres {
			if p, ok := pres.Presentation(ctx, lib); ok {
				view.Media = p.Media
				view.Card = lib.EffectiveCardShape(p.Card)
				view.DateDisplay = p.DateDisplay
				view.Experience = core.EffectiveLibraryExperience(p.Experience, p.Media)
				view.Tabs = p.Tabs
				view.Sorts = p.Sorts
				view.SortLabels = p.SortLabels
				view.Facets = p.Facets
				if len(p.HiddenFacets) > 0 {
					view.Facets = slices.DeleteFunc(slices.Clone(p.Facets), func(f frontend.ViewFacet) bool {
						return p.HiddenFacets[f.ID]
					})
				}
				view.ListLevels = p.ListLevels
				view.KindLevels = p.KindLevels
			}
		}
		if view.Card == "" && lib.CardShape != "" {
			view.Card = lib.EffectiveCardShape("")
		}
		if lib.TabsCustomized && len(view.Tabs) == 0 && len(lib.Tabs) > 0 {
			view.Tabs = libraryTabsToViewTabs(lib.Tabs, view.Sorts, false)
		}
	} else {
		view.Card = lib.EffectiveCardShape("")
		srcTabs := lib.Tabs
		if !lib.TabsCustomized {
			if lib.FolderOnly() {
				srcTabs = core.DefaultLocalFoldersTabs()
			} else {
				srcTabs = core.DefaultCatalogueTabs()
			}
		}
		view.Tabs = libraryTabsToViewTabs(srcTabs, defaultCatalogueSortIDs, true)
		if lib.HasFolderSources() {
			view.ListLevels = []string{"folder"}
			view.KindLevels = []core.KindLevelView{
				{Key: "folder", Label: "Folders", Media: core.MediaClassVideo, Role: string(core.MediaRoleCollection)},
				{Key: "video", Label: "Videos", Parent: "folder", Media: core.MediaClassVideo, Role: string(core.MediaRoleItem)},
			}
		}
	}
	for _, tab := range lib.Tabs {
		if tab.Hidden && tab.Kind == core.TabLibrary {
			view.HiddenBrowseTabs = append(view.HiddenBrowseTabs, libraryTabToView(tab))
		}
	}
	return view, nil
}

func (s *Service) libraryHasRatedItems(ctx context.Context, v *core.User, lib core.Library, mt core.MediaType) (bool, error) {
	if lib.IsPluginBacked() {
		if reader, ok := s.d.PluginLibraries.(interface {
			HasRatedItems(context.Context, core.Library, string) (bool, error)
		}); ok {
			return reader.HasRatedItems(core.WithCatalogViewer(ctx, v), lib, v.MaxContentRating)
		}
		return true, nil
	}
	if lib.Source == core.LibraryCollection && lib.CollectionID <= 0 {
		return false, nil
	}
	if s.d.HasBrowsable == nil {
		return true, nil
	}
	f := s.libraryBrowseFilter(ctx, v, lib, core.Filter{Type: mt, MaxContentRating: v.MaxContentRating})
	present, err := s.d.HasBrowsable(ctx, f)
	if err != nil || present {
		return present, err
	}
	if lib.HasFolderSources() && s.d.LocalPersonal != nil && (v.MaxContentRating == "" || !contentrating.EnforceExceeds(contentrating.EffectiveEnforcement("", "", false, nil), v.MaxContentRating)) {
		n, perr := s.d.LocalPersonal.Count(ctx, v, lib)
		if perr == nil && n > 0 {
			return true, nil
		}
	}
	return false, nil
}

// libraryIsRuleSubset reports whether lib narrows a broader canonical catalogue
// with rules, a hide default, narrower sources, or a collection.
func libraryIsRuleSubset(lib core.Library) bool {
	if core.IsBuiltinLibrary(lib.ID) || lib.Source == core.LibraryPlugin {
		return false
	}
	if lib.Source == core.LibraryCollection || lib.FolderOnly() {
		return true
	}
	if lib.Source != core.LibraryCatalog {
		return false
	}
	if len(lib.Rules) > 0 || (lib.VisibilityDefault != "" && lib.VisibilityDefault != "show") {
		return true
	}
	if len(lib.Sources) == 0 {
		return false
	}
	kind := filterMediaType(lib)
	for _, src := range lib.Sources {
		if (kind == core.TypeMovie && src == "tmdb-movies") || (kind == core.TypeShow && src == "tmdb-tv") {
			return false
		}
	}
	return true
}

func (s *Service) allowedFilterLibraries(ctx context.Context, v *core.User) []core.Library {
	libs, _ := s.readFilterLibraries(ctx, v)
	return libs
}

func (s *Service) readFilterLibraries(ctx context.Context, v *core.User) ([]core.Library, error) {
	if s.d.PluginLibraries == nil || v == nil {
		return nil, nil
	}
	return reqmemo.Do(ctx, fmt.Sprintf("experience:filterlibs:%p:%d", s, v.ID), func() ([]core.Library, error) {
		all, err := s.d.PluginLibraries.Libraries(ctx)
		if err != nil {
			return nil, err
		}
		return s.filterPublishedLibraries(ctx, v, all), nil
	})
}

func (s *Service) filterPublishedLibraries(ctx context.Context, v *core.User, all []core.Library) []core.Library {
	var out []core.Library
	for _, lib := range all {
		if !lib.Hidden && (lib.Source == core.LibraryCatalog || lib.Source == core.LibraryCollection && lib.CollectionID > 0) && v.AllowsLibrary(lib.ID) {
			if _, _, ok := s.publishedLibrary(ctx, lib); ok {
				out = append(out, lib)
			}
		}
	}
	return out
}

func withoutSectionCheck(vis Visibility) Visibility {
	vis.SectionFor = nil
	vis.TitleScope = nil
	vis.PrepareTitleScope = nil
	return vis
}

func (s *Service) canonicalSearchSection(typ core.MediaType, legacy func(core.MediaType) (int, bool)) (int, bool) {
	if s.d.PluginLibraries == nil {
		return legacy(typ)
	}
	switch typ {
	case core.TypeMovie:
		return int(core.LibraryMovies), true
	case core.TypeShow, core.TypeSeason, core.TypeEpisode:
		return int(core.LibraryShows), true
	default:
		return legacy(typ)
	}
}

// sectionOrFilterAllowed reports whether v may access a TMDB title via either
// its canonical built-in library or an allowed, published filter library whose
// saved predicate matches the title (or its parent show for seasons/episodes).
func (s *Service) sectionOrFilterAllowed(ctx context.Context, v *core.User, title *core.Title, sectionFor func(core.MediaType) (int, bool)) bool {
	ok, _ := s.readSectionOrFilterAllowed(ctx, v, title, sectionFor)
	return ok
}

func (s *Service) readSectionOrFilterAllowed(ctx context.Context, v *core.User, title *core.Title, sectionFor func(core.MediaType) (int, bool)) (bool, error) {
	if title == nil || sectionFor == nil {
		return false, nil
	}
	var readErr error
	id, ok := s.canonicalSearchSection(title.Type, sectionFor)
	if ok && SectionAllowed(v, id) {
		if s.d.PluginLibraries == nil {
			return true, nil
		}
		// Ensure the canonical built-in library itself has not been hidden on this protocol.
		lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(id))
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			readErr = err
		}
		if err == nil {
			_, _, pub := s.publishedLibrary(ctx, lib)
			if pub && lib.Source == core.LibraryBuiltin {
				return true, nil
			}
		}
	}
	filterLibs, err := s.readFilterLibraries(ctx, v)
	if err != nil {
		return false, err
	}
	if len(filterLibs) == 0 {
		return false, readErr
	}
	// A published, unrestricted TMDB source includes remote search summaries
	// as well as stored rows. Requiring a row here both hides those summaries
	// and adds a membership query for every card on Home. Viewer safety is
	// still applied by the caller after this library-admission check.
	kind := title.Type
	if kind == core.TypeEpisode || kind == core.TypeSeason {
		kind = core.TypeShow
	}
	for _, lib := range filterLibs {
		rules := lib.Rules
		if core.IsBuiltinLibrary(lib.ID) {
			rules = core.WithoutLibraryScopedRules(rules)
		}
		if lib.Source != core.LibraryCatalog || filterMediaType(lib) != kind || lib.RulesBroken || len(rules) != 0 || (lib.VisibilityDefault != "" && lib.VisibilityDefault != "show") {
			continue
		}
		if len(lib.Sources) == 0 {
			return true, nil
		}
		for _, source := range lib.Sources {
			if kind == core.TypeMovie && source == "tmdb-movies" || kind == core.TypeShow && source == "tmdb-tv" {
				return true, nil
			}
		}
	}
	target := title
	if (title.Type == core.TypeSeason || title.Type == core.TypeEpisode) && title.ShowKey != 0 && s.d.CachedGet != nil {
		show, err := s.d.CachedGet(ctx, title.ShowKey)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return false, err
		}
		if err != nil || show == nil {
			return false, readErr
		}
		target = show
	}
	for _, lib := range filterLibs {
		wantType := filterMediaType(lib)
		if wantType != "" && target.Type != wantType {
			continue
		}
		if lib.Source == core.LibraryCollection {
			// A collection's shared membership is a semi-join, one indexed
			// read per collection library for the title's key.
			ok, err := s.d.PluginLibraries.MemberOf(ctx, lib, target.Key)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				readErr = err
			}
			if err == nil && ok {
				return true, nil
			}
			continue
		}
		// Membership includes sources and the visible policy in one indexed read.
		membershipKey := target.Key
		if lib.ArrBacked() || lib.FolderOnly() {
			membershipKey = title.Key
		}
		member, err := s.d.PluginLibraries.MemberOf(ctx, lib, membershipKey)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			readErr = err
		}
		if err == nil && member {
			return true, nil
		}

	}
	return false, readErr
}

// sectionOrFilterAllowedBatch is sectionOrFilterAllowed evaluated across a
// slice of titles with one set-based membership query per custom filter or
// collection library instead of one query per title.
func (s *Service) sectionOrFilterAllowedBatch(ctx context.Context, v *core.User, titles []core.Title, sectionFor func(core.MediaType) (int, bool)) map[core.RatingKey]bool {
	return s.sectionOrFilterAllowedBatchWithParents(ctx, v, titles, sectionFor, s.d.ParentTitles)
}

func (s *Service) sectionOrFilterAllowedBatchWithParents(ctx context.Context, v *core.User, titles []core.Title, sectionFor func(core.MediaType) (int, bool), readParents parentTitleReader) map[core.RatingKey]bool {
	allowed, _ := s.readSectionOrFilterAllowedBatch(ctx, v, titles, sectionFor, readParents)
	return allowed
}

func (s *Service) readSectionOrFilterAllowedBatch(ctx context.Context, v *core.User, titles []core.Title, sectionFor func(core.MediaType) (int, bool), readParents parentTitleReader) (map[core.RatingKey]bool, error) {
	return s.readLibraryAdmissionBatch(ctx, v, titles, sectionFor, readParents, nil)
}

func (s *Service) readLibraryAdmissionBatch(ctx context.Context, v *core.User, titles []core.Title, sectionFor func(core.MediaType) (int, bool), readParents parentTitleReader, admit func(core.RatingKey, core.Library)) (map[core.RatingKey]bool, error) {
	allowed := make(map[core.RatingKey]bool, len(titles))
	var readErr error
	recordError := func(err error) {
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			readErr = err
		}
	}
	if sectionFor == nil || len(titles) == 0 {
		return allowed, readErr
	}
	builtinOK := map[core.MediaType]bool{}
	builtinLibraries := map[core.MediaType]core.Library{}
	builtinChecked := map[core.MediaType]bool{}
	checkBuiltin := func(typ core.MediaType) bool {
		if builtinChecked[typ] {
			return builtinOK[typ]
		}
		builtinChecked[typ] = true
		id, ok := s.canonicalSearchSection(typ, sectionFor)
		if !ok || !SectionAllowed(v, id) {
			return false
		}
		if s.d.PluginLibraries == nil {
			builtinOK[typ] = true
			return true
		}
		lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(id))
		recordError(err)
		if err == nil {
			_, _, pub := s.publishedLibrary(ctx, lib)
			if pub && lib.Source == core.LibraryBuiltin {
				builtinOK[typ] = true
				builtinLibraries[typ] = lib
				return true
			}
		}
		return false
	}

	var remaining []int
	for i := range titles {
		if titles[i].Key.IsPluginKey() || s.IsLocalPersonalKey(titles[i].Key) || (admit != nil && titles[i].Key.IsLocalPersonalKey()) {
			continue
		}
		if checkBuiltin(titles[i].Type) {
			allowed[titles[i].Key] = true
			if admit != nil {
				admit(titles[i].Key, builtinLibraries[titles[i].Type])
			}
		} else {
			remaining = append(remaining, i)
		}
	}
	if len(remaining) == 0 {
		return allowed, readErr
	}
	filterLibs, err := s.readFilterLibraries(ctx, v)
	recordError(err)
	if len(filterLibs) == 0 {
		return allowed, readErr
	}
	unrestrictedKind := map[core.MediaType]core.Library{}
	for _, lib := range filterLibs {
		rules := lib.Rules
		if core.IsBuiltinLibrary(lib.ID) {
			rules = core.WithoutLibraryScopedRules(rules)
		}
		if lib.Source != core.LibraryCatalog || lib.RulesBroken || len(rules) != 0 || (lib.VisibilityDefault != "" && lib.VisibilityDefault != "show") {
			continue
		}
		kind := filterMediaType(lib)
		if len(lib.Sources) == 0 {
			unrestrictedKind[kind] = lib
			continue
		}
		for _, source := range lib.Sources {
			if kind == core.TypeMovie && source == "tmdb-movies" || kind == core.TypeShow && source == "tmdb-tv" {
				unrestrictedKind[kind] = lib
				break
			}
		}
	}

	var needMember []int
	var parentKeys []core.RatingKey
	seenParent := map[core.RatingKey]bool{}
	for _, idx := range remaining {
		t := &titles[idx]
		kind := t.Type
		if kind == core.TypeEpisode || kind == core.TypeSeason {
			kind = core.TypeShow
		}
		// The broad catalogue grant includes remote TMDB summaries. Stored
		// manual, local and allocated titles still need their own membership.
		canonical := t.Key.Kind() == core.KindMovie || t.Key.Kind() == core.KindShow || t.Key.Kind() == core.KindSeason || t.Key.Kind() == core.KindEpisode
		if lib, unrestricted := unrestrictedKind[kind]; unrestricted && (admit == nil || (canonical && !t.Key.Allocated() && t.ManualType == "")) {
			allowed[t.Key] = true
			if admit != nil {
				admit(t.Key, lib)
			}
			continue
		}
		needMember = append(needMember, idx)
		if t.Type == core.TypeSeason || t.Type == core.TypeEpisode {
			show := t.ShowKey
			if show == 0 && admit != nil {
				show = seriesOfTitle(*t)
			}
			if show != 0 && !seenParent[show] {
				seenParent[show] = true
				parentKeys = append(parentKeys, show)
			}
		}
	}
	if len(needMember) == 0 {
		return allowed, readErr
	}

	shows := map[core.RatingKey]core.Title{}
	if len(parentKeys) > 0 {
		switch {
		case readParents != nil:
			shows, err = readParents(ctx, parentKeys)
			recordError(err)
		case s.d.CachedGetMany != nil:
			shows, err = s.d.CachedGetMany(ctx, parentKeys)
			recordError(err)
		case s.d.CachedGet != nil:
			for _, pk := range parentKeys {
				show, err := s.d.CachedGet(ctx, pk)
				recordError(err)
				if err == nil && show != nil {
					shows[pk] = *show
				}
			}
		}
	}

	type targetRef struct {
		titleKey   core.RatingKey
		targetKey  core.RatingKey
		targetType core.MediaType
	}
	refs := make([]targetRef, 0, len(needMember))
	for _, idx := range needMember {
		t := &titles[idx]
		tk, tt := t.Key, t.Type
		parent := t.ShowKey
		if parent == 0 && admit != nil && (t.Type == core.TypeSeason || t.Type == core.TypeEpisode) {
			parent = seriesOfTitle(*t)
		}
		if (t.Type == core.TypeSeason || t.Type == core.TypeEpisode) && parent != 0 {
			if show, ok := shows[parent]; ok {
				tk, tt = show.Key, show.Type
			} else if s.d.CachedGet != nil {
				continue
			}
		}
		refs = append(refs, targetRef{titleKey: t.Key, targetKey: tk, targetType: tt})
	}

	batcher, hasBatcher := s.d.PluginLibraries.(interface {
		MembersOf(context.Context, core.Library, []core.RatingKey) (map[core.RatingKey]bool, error)
	})
	for _, lib := range filterLibs {
		if admit != nil && lib.RulesBroken {
			continue
		}
		wantType := filterMediaType(lib)
		perChild := lib.ArrBacked() || lib.FolderOnly()
		var unchecked []core.RatingKey
		seenTarget := map[core.RatingKey]bool{}
		for _, ref := range refs {
			if allowed[ref.titleKey] || (wantType != "" && ref.targetType != wantType) {
				continue
			}
			mKey := ref.targetKey
			if perChild {
				mKey = ref.titleKey
			}
			if seenTarget[mKey] {
				continue
			}
			seenTarget[mKey] = true
			unchecked = append(unchecked, mKey)
		}
		if len(unchecked) == 0 {
			continue
		}
		var members map[core.RatingKey]bool
		var membershipErr error
		if hasBatcher {
			members, membershipErr = batcher.MembersOf(ctx, lib, unchecked)
		} else if !core.IsBuiltinLibrary(lib.ID) && s.d.LibraryMembers != nil {
			m, _, ok, err := s.d.LibraryMembers(ctx, lib.ID, unchecked)
			membershipErr = err
			if err == nil && ok {
				members = m
			}
		}
		if admit == nil && (members == nil || membershipErr != nil) && s.d.PluginLibraries != nil {
			membershipErr = nil
			members = make(map[core.RatingKey]bool, len(unchecked))
			for _, k := range unchecked {
				ok, err := s.d.PluginLibraries.MemberOf(ctx, lib, k)
				recordError(err)
				if err == nil && ok {
					members[k] = true
				}
			}
		}
		recordError(membershipErr)
		if membershipErr != nil && admit != nil {
			continue
		}
		for _, ref := range refs {
			mKey := ref.targetKey
			if perChild {
				mKey = ref.titleKey
			}
			if !allowed[ref.titleKey] && (wantType == "" || ref.targetType == wantType) && members[mKey] {
				allowed[ref.titleKey] = true
				if admit != nil {
					admit(ref.titleKey, lib)
				}
			}
		}
	}
	return allowed, readErr
}

// movieSectionLibraries classifies how v may access movies via built-in or
// custom filter/collection libraries. unrestricted is true when every visible
// movie is admitted without per-library filtering.
func (s *Service) movieSectionLibraries(ctx context.Context, v *core.User) (unrestricted bool, libs []core.Library) {
	if s.d.Visibility.SectionFor != nil {
		if id, ok := s.d.Visibility.SectionFor(core.TypeMovie); ok && SectionAllowed(v, id) {
			if s.d.PluginLibraries == nil {
				return true, nil
			}
			if lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(id)); err == nil {
				_, _, pub := s.publishedLibrary(ctx, lib)
				if pub && lib.Source == core.LibraryBuiltin {
					return true, nil
				}
			}
		}
	}
	for _, lib := range s.allowedFilterLibraries(ctx, v) {
		if mt := filterMediaType(lib); mt != "" && mt != core.TypeMovie {
			continue
		}
		rules := lib.Rules
		if core.IsBuiltinLibrary(lib.ID) {
			rules = core.WithoutLibraryScopedRules(rules)
		}
		if lib.Source == core.LibraryCatalog && !lib.RulesBroken && len(rules) == 0 && (lib.VisibilityDefault == "" || lib.VisibilityDefault == "show") {
			if len(lib.Sources) == 0 {
				return true, nil
			}
			for _, src := range lib.Sources {
				if src == "tmdb-movies" {
					return true, nil
				}
			}
		}
		libs = append(libs, lib)
	}
	return false, libs
}

func (s *Service) pluginItem(ctx context.Context, v *core.User, key core.RatingKey) (PluginItemView, error) {
	if s.d.PluginLibraries == nil || !key.IsPluginKey() {
		return PluginItemView{}, core.ErrNotFound
	}
	piv, err := s.d.PluginLibraries.Item(ctx, key)
	if err != nil {
		return PluginItemView{}, err
	}
	if !s.pluginItemAllowed(ctx, v, piv) {
		return PluginItemView{}, core.ErrNotFound
	}
	return piv, nil
}

func (s *Service) pluginItemAllowed(ctx context.Context, v *core.User, piv PluginItemView) bool {
	return s.pluginItemAllowedCached(ctx, v, piv, nil)
}

func (s *Service) pluginItemAllowedCached(ctx context.Context, v *core.User, piv PluginItemView, pubCache map[core.LibraryID]bool) bool {
	return s.allowedPluginViews(ctx, v, map[core.RatingKey]PluginItemView{piv.Title.Key: piv}, pubCache)[piv.Title.Key]
}

// allowedPluginViews resolves collection grants once per matching library for
// the whole page, after the ordinary viewer and publication checks.
func (s *Service) allowedPluginViews(ctx context.Context, v *core.User, views map[core.RatingKey]PluginItemView, pubCache map[core.LibraryID]bool) map[core.RatingKey]bool {
	allowed := make(map[core.RatingKey]bool, len(views))
	if v == nil {
		return allowed
	}
	if pubCache == nil {
		pubCache = make(map[core.LibraryID]bool)
	}
	type kind struct{ plugin, key string }
	pending := make(map[kind][]core.RatingKey)
	if len(views) > 1 && !s.pluginPolicyPassive(v) {
		titles := make([]core.Title, 0, len(views))
		for _, piv := range views {
			titles = append(titles, piv.Title)
		}
		ctx = s.preparePageVisibility(ctx, v, titles)
	}
	for key, piv := range views {
		if piv.Title.Key == 0 || !TitleAllowedContext(ctx, s.d.Visibility.Policy, v, &piv.Title) {
			continue
		}
		if v.MaxContentRating != "" && contentrating.EnforceExceeds(contentrating.EffectiveEnforcement(piv.Title.EnforcementRating, piv.Title.ContentRating, piv.Title.Adult, piv.Title.Keywords), v.MaxContentRating) {
			continue
		}
		home := piv.Library
		if v.AllowsLibrary(home.ID) {
			ok, seen := pubCache[home.ID]
			if !seen {
				_, _, ok = s.publishedLibrary(ctx, home)
				pubCache[home.ID] = ok
			}
			if ok {
				allowed[key] = true
				continue
			}
		}
		if !home.Hidden && s.d.PluginLibraries.IsPluginLibraryActive(ctx, home) {
			label := kind{home.PluginID, home.KindKey}
			pending[label] = append(pending[label], key)
		}
	}
	if len(pending) == 0 {
		return allowed
	}
	batcher, ok := s.d.PluginLibraries.(interface {
		MembersOf(context.Context, core.Library, []core.RatingKey) (map[core.RatingKey]bool, error)
	})
	if !ok {
		return allowed
	}
	libs, err := s.d.PluginLibraries.Libraries(ctx)
	if err != nil {
		return allowed
	}
	ctx = core.WithCatalogViewer(ctx, v)
	for _, lib := range libs {
		keys := pending[kind{lib.PluginID, lib.KindKey}]
		if len(keys) == 0 || lib.Source != core.LibraryCollection || lib.CollectionID <= 0 || !v.AllowsLibrary(lib.ID) {
			continue
		}
		if _, _, ok := s.publishedLibrary(ctx, lib); !ok {
			continue
		}
		members, err := batcher.MembersOf(ctx, lib, keys)
		if err != nil {
			continue
		}
		for key, ok := range members {
			if ok {
				allowed[key] = true
			}
		}
	}
	return allowed
}

// sanitizePluginLibraryQuery removes sorts and filters a plugin library has
// not declared so undeclared caller parameters are ignored gracefully instead
// of returning empty pages or errors.
func musicArtistListing(q frontend.ItemQuery) bool {
	return len(q.Types) == 0 && len(q.UnservedTypes) == 1 && q.UnservedTypes[0] == "musicartist" &&
		(q.Sort == core.SortTitle || q.Sort == core.SortPlayCount || q.Sort == core.SortAlbumCount)
}

func (s *Service) sanitizePluginLibraryQuery(ctx context.Context, lib core.Library, q frontend.ItemQuery) frontend.ItemQuery {
	pres, ok := s.d.PluginLibraries.(PluginPresentationLibraries)
	if !ok {
		return q
	}
	p, ok := pres.Presentation(ctx, lib)
	if !ok {
		return q
	}
	if !musicArtistListing(q) && q.Sort != "" && !q.Sort.IsLastViewed() && q.Sort != core.SortKey && q.Sort != core.SortUpdated && !slices.Contains(p.Sorts, string(q.Sort)) {
		q.Sort, q.Desc = "", false
	}
	declared := make(map[string]bool, len(p.Facets))
	for _, vf := range p.Facets {
		declared[vf.ID] = true
	}
	f := core.Filter{
		Query:       q.Filter.Query,
		Person:      q.Filter.Person,
		TabRules:    q.Filter.TabRules,
		TabFallback: q.Filter.TabFallback,
		// Owner tags apply to every library, declared or not: dropping them
		// would answer a tag link with the plugin's whole catalogue.
		Tags:     q.Filter.Tags,
		TagNames: q.Filter.TagNames,
	}
	if len(q.Filter.Genres) > 0 && (declared["genre"] || declared["genres"] || declared["tags"]) {
		f.Genres = q.Filter.Genres
	}
	if declared["studio"] || declared["studios"] || declared["publisher"] || declared["author"] || declared["channel"] {
		f.Studio, f.Studios = q.Filter.Studio, q.Filter.Studios
	}
	for k, vals := range q.Filter.Facets {
		if declared[k] && len(vals) > 0 {
			if f.Facets == nil {
				f.Facets = make(map[string][]string)
			}
			f.Facets[k] = vals
		}
	}
	if declared["year"] && (f.Facets == nil || len(f.Facets["year"]) == 0) {
		if q.Filter.YearFrom > 0 && q.Filter.YearFrom == q.Filter.YearTo {
			if f.Facets == nil {
				f.Facets = make(map[string][]string)
			}
			f.Facets["year"] = []string{strconv.Itoa(q.Filter.YearFrom)}
		} else if len(q.Filter.Years) > 0 {
			if f.Facets == nil {
				f.Facets = make(map[string][]string)
			}
			for _, y := range q.Filter.Years {
				f.Facets["year"] = append(f.Facets["year"], strconv.Itoa(y))
			}
		}
	}
	q.Filter = f
	return q
}

// pluginQuerySQLReady reports whether every predicate in q's shape is one
// the plugin item store applies itself in SQL: sort and keyset order, the
// type-to-level mapping, genres/studio/facets, person, tab and library
// policy, watched state, the content-rating cap and excluded keys. Viewer
// predicates are handled separately by pluginBrowseQuery, which folds them
// into the query that reaches the store.
func pluginQuerySQLReady(q frontend.ItemQuery) bool {
	if q.AdjacentTo != 0 || q.StartAt != 0 || q.Season != nil || q.RegularEpisodesOnly || q.Resumable {
		return false
	}
	if q.Favorite != nil && *q.Favorite {
		// Plugin titles are never favourites; the walk answers empty.
		return false
	}
	f := q.Filter
	return len(f.IncludeKeys) == 0 &&
		f.Type == "" &&
		f.YearFrom == 0 && f.YearTo == 0 && len(f.Years) == 0 && len(f.ExcludeYears) == 0 &&
		len(f.ReleasedFilters) == 0 && f.MinRating == 0 && f.MaxRating == 0 && len(f.ExcludeRatings) == 0 &&
		f.MinRuntime == 0 && f.MaxRuntime == 0 && len(f.ExcludeRuntimes) == 0 &&
		len(f.Languages) == 0 && len(f.Countries) == 0 && len(f.ExcludeCountries) == 0 &&
		len(f.ContentRatings) == 0 && len(f.ExcludeContentRatings) == 0 && f.MinContentRating == "" &&
		len(f.IncludeCollectionNames) == 0 && len(f.ExcludeCollectionNames) == 0 &&
		f.Collection == 0 && len(f.Collections) == 0 && len(f.ExcludeCollections) == 0 &&
		len(f.Tags) == 0 && len(f.TagNames) == 0 &&
		len(f.Credits) == 0 && len(f.StudioFilters) == 0 && len(f.TitleFilters) == 0 &&
		f.FirstCharacter == "" &&
		f.NameStartsWith == "" && f.NameStartsWithOrGreater == "" && f.NameLessThan == "" &&
		f.Query == ""
}

// pluginPolicyPassive reports whether the access policy provably admits
// every plugin title for v: no viewer restriction the policy can state,
// and no catalogue viewer rules that judge titles on their facts. Projected
// plugin titles are never Adult, so the mandatory guard adds nothing here.
// With no ViewerRules source a non-nil policy is treated as judging, so a
// partially wired service keeps the in-process check.
func (s *Service) pluginPolicyPassive(v *core.User) bool {
	return s.pluginPolicyPassiveFor(context.Background(), v, core.Library{}, frontend.ItemQuery{}, false)
}

// PluginQueryTypes is an optional capability of a plugin library adapter: it
// names the core media types of the levels a browse query reads, the same
// levels the store picks. ok is false when it cannot tell.
type PluginQueryTypes interface {
	BrowseMediaTypes(ctx context.Context, lib core.Library, q frontend.ItemQuery) (types []core.MediaType, ok bool)
}

// PluginBrowseSkipper is an optional capability of a plugin library adapter:
// it returns the keyset cursor that follows the first n rows of a browse,
// reading no more than the sort key and ref of each skipped row. skipped is
// the number of rows passed; next is empty when no row follows them. ok is
// false when it cannot (a sort or shape it does not support); the caller then
// pages with Browse.
type PluginBrowseSkipper interface {
	SkipBrowse(ctx context.Context, lib core.Library, q frontend.ItemQuery, cursor string, n int) (next string, skipped int, ok bool, err error)
}

// PluginCatalogRevision is an optional capability of a plugin library adapter:
// it reports the revision of the stored catalogue, a number that changes
// whenever an item is added, changed or removed. It is one value for every
// plugin library. ok is false when the adapter has none. Cached page cursors
// are keyed by it: a cursor is a position in the catalogue as it stood, and
// after an insert or delete ahead of it the same offset is a different row.
type PluginCatalogRevision interface {
	CatalogRevision(ctx context.Context) (revision uint64, ok bool)
}

// pluginCursorScope appends the catalogue revision to a cursor scope, so
// checkpoints taken before a catalogue change never match after it. An empty
// scope means the adapter cannot currently establish a committed revision.
func (s *Service) pluginCursorScope(ctx context.Context, scope string) string {
	if r, ok := s.d.PluginLibraries.(PluginCatalogRevision); ok {
		if rev, ok := r.CatalogRevision(ctx); ok {
			return scope + ":rev:" + strconv.FormatUint(rev, 10)
		}
		return ""
	}
	return scope
}

// readCommittedPluginPage brackets the keyset walk with the committed
// catalogue revision. When a write crosses the walk, discard the result
// and restart inside the same request. Bound recovery under sustained writes
// so a reader never spins while holding the frontend request.
func (s *Service) readCommittedPluginPage(ctx context.Context, scope string, lib *core.Library, q frontend.ItemQuery, read func(string, func(int, string)) (core.Page, error), extra ...core.Library) (core.Page, error) {
	if lib != nil && lib.Source == core.LibraryCollection {
		if _, ok := s.d.PluginLibraries.(interface {
			CollectionBrowseRevision(context.Context, core.Library) (string, error)
		}); !ok {
			return read("", func(int, string) {})
		}
	}
	revision := func() (string, error) {
		rev := s.pluginCursorScope(ctx, scope)
		if rev == "" {
			return "", nil
		}
		members := extra
		if lib != nil && lib.Source == core.LibraryCollection {
			members = append(members, *lib)
		}
		if len(members) == 0 {
			return rev, nil
		}
		source, ok := s.d.PluginLibraries.(interface {
			CollectionBrowseRevision(context.Context, core.Library) (string, error)
		})
		if !ok {
			return "", nil
		}
		for _, library := range members {
			memberRev, err := source.CollectionBrowseRevision(ctx, library)
			if err != nil {
				return "", err
			}
			rev += fmt.Sprintf(":members:%d:%s", library.ID, memberRev)
		}
		return rev, nil
	}
	var lastPage core.Page
	var havePage bool
	for range 3 {
		revisionScope, err := revision()
		if err != nil {
			return core.Page{}, err
		}
		prefix := ""
		// Collection ranks already account for live watch state. A saved
		// offset from an earlier watch state may identify a different row.
		if revisionScope != "" && !q.Sort.IsLastViewed() && !(lib != nil && lib.Source == core.LibraryCollection && q.Watched != nil) {
			prefix = pluginCursorPrefix(revisionScope, q)
		}
		type checkpointEntry struct {
			offset int
			cursor string
		}
		var older, latest checkpointEntry
		checkpoint := func(offset int, cursor string) {
			if cursor != "" {
				older, latest = latest, checkpointEntry{offset, cursor}
			}
		}
		page, err := read(prefix, checkpoint)
		if err != nil {
			return core.Page{}, err
		}
		lastPage, havePage = page, true
		if revisionScope == "" {
			return page, nil
		}
		current, err := revision()
		if err != nil {
			return core.Page{}, err
		}
		if current == revisionScope {
			s.pluginCursors.put(prefix, older.offset, older.cursor)
			s.pluginCursors.put(prefix, latest.offset, latest.cursor)
			return page, nil
		}
		if err := ctx.Err(); err != nil {
			return core.Page{}, err
		}
	}
	if havePage {
		// Under sustained catalogue writes (such as a large background sync),
		// serve the latest freshly read page without caching unstable cursor
		// checkpoints rather than returning a 500 to a paging client.
		return lastPage, nil
	}
	return core.Page{}, fmt.Errorf("plugin catalogue changed while paging")
}

// pluginCatalogRulesApply reports whether catalogue viewer rules can judge
// any title q may return. They judge only movie and show titles (see
// libraryfilter.Filter.MatchedHideRule), so a query that reads only other
// levels (music albums and tracks) is out of their reach. Unknown means yes.
func (s *Service) pluginCatalogRulesApply(ctx context.Context, lib core.Library, q frontend.ItemQuery) bool {
	r, ok := s.d.PluginLibraries.(PluginQueryTypes)
	if !ok {
		return true
	}
	types, ok := r.BrowseMediaTypes(ctx, lib, q)
	if !ok || len(types) == 0 {
		return true
	}
	for _, t := range types {
		if t == core.TypeMovie || t == core.TypeShow {
			return true
		}
	}
	return false
}

// pluginPolicyPassiveFor is pluginPolicyPassive for a page request: when
// narrow is set, catalogue rules that cannot judge what q returns do not
// count as judging.
func (s *Service) pluginPolicyPassiveFor(ctx context.Context, v *core.User, lib core.Library, q frontend.ItemQuery, narrow bool) bool {
	if s.d.Visibility.Policy == nil {
		return true
	}
	if ViewerRestricted(s.d.Visibility.Policy, v) {
		return false
	}
	if s.d.ViewerRules == nil {
		return false
	}
	_, judged := s.d.ViewerRules(v)
	return !judged || (narrow && !s.pluginCatalogRulesApply(ctx, lib, q))
}

// pluginShareCap folds plex.tv share filters to the one clause the plugin
// store can apply: a content-rating cap, and only when the movie and
// television caps agree (one library page can hold either projected type).
func pluginShareCap(movie, television core.Filter) (string, bool) {
	for _, f := range []core.Filter{movie, television} {
		// Plugin titles carry no owner tags: an allow-only tag list (or a
		// strict share label) hides them all, which only the in-process
		// walk decides. An excluded tag never matches them.
		if len(f.ContentRatings) > 0 || len(f.ExcludeContentRatings) > 0 || f.MinContentRating != "" ||
			len(f.IncludeCollectionNames) > 0 || len(f.ExcludeCollectionNames) > 0 ||
			len(f.RequireViewerTags) > 0 || f.AnyOwnerTag {
			return "", false
		}
	}
	if movie.MaxContentRating != television.MaxContentRating {
		return "", false
	}
	return movie.MaxContentRating, true
}

// pluginBrowseQuery folds the viewer's predicates into q so the store
// applies them in SQL before counting and paging: the content-rating cap
// (the viewer's own plus any share cap) via Filter.MaxContentRating,
// policy-blocked genres via Filter.ExcludeGenres, and hidden keys via
// Filter.ExcludeKeys. ok is false when a predicate has no SQL form
// (fact-judging viewer rules, share rating/label clauses), leaving the
// caller on the in-process walk. Blocked keywords need no push: projected
// plugin titles never carry Keywords, so they can never match.
func (s *Service) pluginBrowseQuery(ctx context.Context, v *core.User, lib core.Library, q frontend.ItemQuery) (frontend.ItemQuery, bool) {
	shape := q
	if f := shape.Filter.ReleasedFilters; len(f) == 1 && f[0].Op == ">=" {
		shape.Filter.ReleasedFilters = nil
	}
	if v == nil || !pluginQuerySQLReady(shape) {
		return q, false
	}
	out := q
	out.Filter.MaxContentRating = tightenRating(q.Filter.MaxContentRating, v.MaxContentRating)
	if PluginProjectedPredicate(ctx, lib.ID).Complete {
		return out, true
	}
	if s.d.PageExclusions == nil {
		if s.pluginPolicyPassiveFor(ctx, v, lib, q, true) {
			return out, true
		}
		return q, false
	}
	// Catalogue rules judge only movie and show titles; a query that reads
	// other levels (music albums, tracks) is not held back by them.
	if PluginProjectedPredicate(ctx, lib.ID).Where == "" {
		if s.d.ViewerRules != nil {
			if _, judged := s.d.ViewerRules(v); judged && s.pluginCatalogRulesApply(ctx, lib, q) {
				return q, false
			}
		} else if s.d.Visibility.Policy != nil && ViewerRestricted(s.d.Visibility.Policy, v) && s.pluginCatalogRulesApply(ctx, lib, q) {
			return q, false
		}
	}
	ex, err := reqmemo.Do(ctx, fmt.Sprintf("experience:plugin-browse-exclusions:%p:%p:%d", s, v, lib.ID), func() (LibraryPageExclusions, error) {
		ex := s.d.PageExclusions(ctx, v, s.d.PluginLibraries.RootMediaType(ctx, lib))
		return ex, ex.Err
	})
	if err != nil || len(ex.Keys) > maxIndexedExclusionSet || len(ex.ExcludeGenres) > 64 {
		return q, false
	}
	shareCap, pushable := pluginShareCap(ex.Movie, ex.Television)
	if !pushable {
		return q, false
	}
	out.Filter.MaxContentRating = tightenRating(out.Filter.MaxContentRating, shareCap)
	out.Filter.ExcludeGenres = append(append([]string{}, ex.ExcludeGenres...), q.Filter.ExcludeGenres...)
	out.Filter.ExcludeKeys = append(append([]core.RatingKey{}, q.Filter.ExcludeKeys...), ex.Keys...)
	return out, true
}

func pluginCursorPrefix(scope string, q frontend.ItemQuery) string {
	watched := "any"
	if q.Watched != nil {
		if *q.Watched {
			watched = "played"
		} else {
			watched = "unplayed"
		}
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s|%v|%v|%v|%v|%v|%t|%t|%s|%+v", scope, q.Level, q.Role, q.Sort, q.Desc, q.Recursive, q.Types, q.UnservedTypes, q.ExcludedTypes, q.MediaBrowserTypes, q.RegularEpisodesOnly, watched, q.Filter)))
	if q.PluginTitleFilter != nil {
		return hex.EncodeToString(sum[:16]) + "|" + core.BrowseFilterKey(*q.PluginTitleFilter) + "|"
	}
	return hex.EncodeToString(sum[:16]) + "|"
}

// pluginTitlesHidden is true when the viewer requires owner tags. Plugin
// items carry no owner tags, so there is no catalogue to walk in that case.
func (s *Service) pluginTitlesHidden(v *core.User) bool {
	policy, ok := s.d.Visibility.Policy.(interface{ PluginTitlesHidden(*core.User) bool })
	return ok && policy.PluginTitlesHidden(v)
}

func (s *Service) pluginLibraryItems(ctx context.Context, v *core.User, lib core.Library, q frontend.ItemQuery) (core.Page, error) {
	// filterPluginTitles admits no plugin titles for this predicate.
	if (q.Favorite != nil && *q.Favorite) || (lib.IsPluginBacked() && s.pluginTitlesHidden(v)) {
		return core.Page{Items: []core.Title{}, TotalExact: true}, nil
	}
	// Opening a studio or performer starts its fill. MediaBrowser serves the
	// stored window while the plugin continues publishing titles.
	expanding := false
	if !q.SeekOnly && !q.SuppressExpand && strings.TrimSpace(q.Filter.Query) == "" {
		if exp, ok := s.d.PluginLibraries.(PluginSliceExpander); ok {
			expanding = exp.MaybeExpand(ctx, lib, q)
		}
	}
	if q.MediaBrowserTypes && responseexpiry.From(ctx) != nil && s.d.PluginBrowseExpiry != nil {
		started := s.pluginRowsNow(ctx)
		boundary, err := s.d.PluginBrowseExpiry(ctx, lib)
		if err != nil {
			boundary = started // Serve the page without retaining an uncertain expiry.
		}
		responseexpiry.Note(ctx, boundary)
	}
	page, err := s.readPluginLibraryItems(ctx, v, lib, q)
	if err != nil {
		return core.Page{}, err
	}
	page.Expanding = expanding
	return page, nil
}

func (s *Service) sortTitlesByLastViewed(ctx context.Context, v *core.User, items []core.Title, desc bool) {
	if len(items) == 0 || v == nil || s.d.State == nil {
		return
	}
	keys := make([]core.RatingKey, len(items))
	for i := range items {
		keys[i] = items[i].Key
	}
	states, err := s.d.State.GetMany(ctx, v.ID, keys)
	if err != nil {
		return
	}
	for i := range items {
		if t := states[items[i].Key].LastViewedAt; !t.IsZero() {
			items[i].LastViewedSortAt = t.UnixNano()
		}
	}
	SortBrowseTimes(items, frontend.ItemQuery{Sort: core.SortLastViewed, Desc: desc})
}

// pluginSearchWindow is how many ranked search hits a library search pages
// through.
const pluginSearchWindow = 500

// IndexedPluginLibraryBrowse identifies the standard MediaBrowser orders
// whose pages use the library's ordering indexes.
func IndexedPluginLibraryBrowse(lib core.Library, q frontend.ItemQuery) bool {
	if lib.Source != core.LibraryPlugin || !q.MediaBrowserTypes || q.Limit <= 0 ||
		q.AdjacentTo != 0 || q.StartAt != 0 || q.Filter.Query != "" {
		return false
	}
	switch q.Sort {
	case "", core.SortTitle, core.SortAdded, core.SortReleased:
		return true
	default:
		return false
	}
}

func (s *Service) readPluginLibraryItems(ctx context.Context, v *core.User, lib core.Library, q frontend.ItemQuery) (core.Page, error) {
	return s.readPluginLibraryIndexedItems(ctx, v, lib, q)
}

func (s *Service) readPluginLibraryIndexedItems(ctx context.Context, v *core.User, lib core.Library, q frontend.ItemQuery) (core.Page, error) {
	boundedTotals := core.BoundedItemTotals(ctx)
	exactTotal := core.ExactListingTotal(ctx)
	if lib.IsPluginBacked() && s.pluginTitlesHidden(v) {
		return core.Page{Items: []core.Title{}, TotalExact: true}, nil
	}
	if v != nil && core.CatalogViewerID(ctx) == 0 {
		ctx = core.WithCatalogViewer(ctx, v)
	}
	if q.SeekOnly && (musicArtistListing(q) || strings.TrimSpace(q.Filter.Query) != "") {
		return core.Page{}, core.ErrLibraryPageUnavailable
	}
	if lib.Source == core.LibraryPlugin && musicArtistListing(q) {
		if reader, ok := s.d.PluginLibraries.(interface {
			BrowseMusicArtists(context.Context, core.Library, frontend.ItemQuery) (core.Page, error)
		}); ok {
			shape := q
			shape.Filter.Query = ""
			if sqlQ, ready := s.pluginBrowseQuery(ctx, v, lib, shape); ready {
				sqlQ.Filter.Query = q.Filter.Query
				return reader.BrowseMusicArtists(ctx, lib, sqlQ)
			}
		}
	}
	if query := strings.TrimSpace(q.Filter.Query); query != "" {
		indexed, err := s.storedSearch(ctx)
		if err != nil {
			return core.Page{}, err
		}
		if indexed {
			q.Filter.Query = ""
			q.SearchView = strconv.FormatInt(int64(lib.ID), 10)
			if q.Limit <= 0 {
				q.Limit = 200
			}
			page, _, err := s.searchJoiningLive(ctx, func(ctx context.Context) (frontend.SearchPage, bool, error) {
				return s.searchStoredPage(ctx, v, query, q.Types, lib, q, true)
			})
			return page.Page, err
		}
		if exactTotal {
			reader, ok := s.d.PluginLibraries.(interface {
				SearchCollectionPage(context.Context, core.Library, string, frontend.ItemQuery, string, int) (PluginBrowsePage, error)
			})
			if !ok {
				return core.Page{}, core.ErrLibraryPageUnavailable
			}
			q.Filter.Query = ""
			if q.PluginTitleFilter == nil {
				q.PluginTitleFilter, q.Filter = core.SplitPluginTitleFilter(q.Filter)
			}
			searchCtx := s.pluginProjectedBrowseContext(ctx, v, lib, q)
			sqlQ, ok := s.pluginBrowseQuery(searchCtx, v, lib, q)
			if !ok {
				return core.Page{}, core.ErrLibraryPageUnavailable
			}
			page, err := reader.SearchCollectionPage(searchCtx, lib, query, sqlQ, "", max(q.Limit, 1))
			return core.Page{Items: page.Items, Total: page.Total, TotalExact: page.TotalExact}, err
		}
		if lib.Source == core.LibraryCollection {
			if reader, ok := s.d.PluginLibraries.(interface {
				SearchCollectionPage(context.Context, core.Library, string, frontend.ItemQuery, string, int) (PluginBrowsePage, error)
			}); ok {
				queryShape := q
				queryShape.Filter.Query = ""
				searchCtx := s.pluginProjectedBrowseContext(ctx, v, lib, queryShape)
				if sqlQ, ok := s.pluginBrowseQuery(searchCtx, v, lib, queryShape); ok {
					queryShape = sqlQ
				}
				// The remaining policies require projected title facts.
				queryShape.Offset, queryShape.NoTotal = 0, true
				want := q.Limit
				if want <= 0 {
					want = 200
				}
				out := make([]core.Title, 0, want)
				var admitted int
				var cursor string
				for {
					step := 200
					if len(out) < want {
						step = min(step, max(1, max(q.Offset, 0)-admitted+want-len(out)))
					}
					page, err := reader.SearchCollectionPage(ctx, lib, query, queryShape, cursor, step)
					if err != nil {
						return core.Page{}, err
					}
					items, err := s.filterPluginTitles(ctx, v, page.Items, queryShape)
					if err != nil {
						return core.Page{}, err
					}
					for _, item := range items {
						if admitted >= max(q.Offset, 0) && len(out) < want {
							out = append(out, item)
						}
						admitted++
					}
					if page.NextCursor == "" || len(out) == want {
						return core.Page{Items: out, Total: admitted, TotalExact: page.NextCursor == ""}, nil
					}
					cursor = page.NextCursor
				}
			}
		}
		page, _, err := s.searchJoiningLive(ctx, func(ctx context.Context) (frontend.SearchPage, bool, error) {
			return s.searchPluginLibraryPage(ctx, v, lib, query, q)
		})
		return page.Page, err
	}

	offset := max(q.Offset, 0)
	limit := q.Limit
	if limit <= 0 {
		limit = 200
	}

	if exactTotal {
		if q.PluginTitleFilter == nil {
			q.PluginTitleFilter, q.Filter = core.SplitPluginTitleFilter(q.Filter)
		}
		sqlCtx := s.pluginProjectedBrowseContext(ctx, v, lib, q)
		sqlQ, ok := s.pluginBrowseQuery(sqlCtx, v, lib, q)
		if !ok {
			return core.Page{}, core.ErrLibraryPageUnavailable
		}
		page, err := s.d.PluginLibraries.Browse(sqlCtx, lib, sqlQ, "", limit)
		return core.Page{Items: page.Items, Total: page.Total, TotalExact: page.TotalExact}, err
	}

	sqlCtx := s.pluginProjectedBrowseContext(ctx, v, lib, q)
	// Fast O(limit) keyset path when the store applies every predicate in
	// SQL, viewer predicates included (pluginBrowseQuery folded them in).
	if sqlQ, ok := s.pluginBrowseQuery(sqlCtx, v, lib, q); ok && q.Limit > 0 {
		ctx, q = sqlCtx, sqlQ
		viewerID := int64(0)
		if v != nil {
			viewerID = v.ID
		}
		scope := fmt.Sprintf("lib:%d:u:%d", lib.ID, viewerID)
		if rule := PluginProjectedPredicate(ctx, lib.ID); rule.Where != "" {
			scope += fmt.Sprintf(":%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%v:%d:%d",
				rule.Where, rule.Args, rule.Oldest.Add(time.Second-time.Nanosecond).Unix(), rule.Upcoming.Unix()))))
		}
		return s.readCommittedPluginPage(ctx, scope, &lib, q, func(prefix string, checkpoint func(int, string)) (core.Page, error) {
			cursor := ""
			curOffset := 0
			if offset > 0 {
				if cached, at, ok := s.pluginCursors.floor(prefix, offset); ok {
					cursor = cached
					curOffset = at
				}
			}
			if q.SeekOnly && !q.MediaBrowserTypes && curOffset != offset {
				return core.Page{}, core.ErrLibraryPageUnavailable
			}
			// Advance keyset cursor up to offset without retaining skipped pages.
			stepQ := q
			stepQ.NoTotal = true
			stepQ.CheapTotal = false
			skipper, _ := s.d.PluginLibraries.(PluginBrowseSkipper)
			if skipper != nil && curOffset < offset {
				next, skipped, ok, err := skipper.SkipBrowse(ctx, lib, stepQ, cursor, offset-curOffset)
				if err != nil {
					return core.Page{}, err
				}
				if ok {
					if next == "" {
						return core.Page{Items: []core.Title{}, Total: curOffset + skipped, TotalExact: lib.Source != core.LibraryCollection || skipped > 0}, nil
					}
					curOffset += skipped
					cursor = next
					checkpoint(curOffset, cursor)
				}
			}
			if q.SeekOnly && curOffset != offset {
				return core.Page{}, core.ErrLibraryPageUnavailable
			}
			for curOffset < offset {
				step := min(offset-curOffset, 500)
				page, err := s.d.PluginLibraries.Browse(ctx, lib, stepQ, cursor, step)
				if err != nil {
					return core.Page{}, err
				}
				if len(page.Items) == 0 || page.NextCursor == "" {
					return core.Page{Items: []core.Title{}, Total: curOffset + len(page.Items), TotalExact: page.TotalExact || lib.Source != core.LibraryCollection}, nil
				}
				curOffset += len(page.Items)
				cursor = page.NextCursor
				checkpoint(curOffset, cursor)
			}
			readQ := q
			if q.SeekOnly && !q.NoTotal && !boundedTotals {
				readQ.NoTotal, readQ.CheapTotal = true, true
			}
			page, err := s.d.PluginLibraries.Browse(ctx, lib, readQ, cursor, limit)
			if err != nil {
				return core.Page{}, err
			}
			if q.SeekOnly && ((!q.NoTotal && !page.TotalExact && !boundedTotals) || (len(page.Items) < limit && page.NextCursor != "")) {
				return core.Page{}, core.ErrLibraryPageUnavailable
			}
			for q.Sort == core.SortKey && len(page.Items) < limit && page.NextCursor != "" && page.NextCursor != cursor {
				cursor = page.NextCursor
				next, err := s.d.PluginLibraries.Browse(ctx, lib, q, cursor, limit-len(page.Items))
				if err != nil {
					return core.Page{}, err
				}
				page.Items = append(page.Items, next.Items...)
				page.NextCursor = next.NextCursor
			}
			if boundedTotals && !page.TotalExact {
				end := offset + len(page.Items)
				if page.NextCursor != "" {
					page.Total = max(page.Total, end+1)
				} else {
					page.Total, page.TotalExact = end, true
				}
			}
			checkpoint(offset+len(page.Items), page.NextCursor)
			if page.Items == nil {
				page.Items = []core.Title{}
			}
			return core.Page{Items: page.Items, Total: page.Total, TotalExact: page.TotalExact, ScanTruncated: lib.Source == core.LibraryCollection && len(page.Items) < limit && page.NextCursor != ""}, nil
		})
	}

	if q.SeekOnly {
		return core.Page{}, core.ErrLibraryPageUnavailable
	}
	// Some viewer predicates require projected facts. Keep applying them
	// before adding items to the page or its count.
	indexed := IndexedPluginLibraryBrowse(lib, q)
	countKey := s.projectedCountKey(ctx, v, lib, q)
	cachedTotal, countCached, finishCount, err := s.pluginCounts.projectedCount(ctx, countKey)
	if err != nil {
		return core.Page{}, err
	}
	var saveTotal bool
	var totalMatched int
	if finishCount != nil {
		defer func() { finishCount(totalMatched, saveTotal) }()
	}
	var permitted []core.Title
	cursor := ""
	needAll := q.AdjacentTo != 0 || q.StartAt != 0 || q.Limit <= 0
	exhausted := false
	scanTruncated := false
	scanQ := q
	scanQ.NoTotal = true
	scanQ.CheapTotal = false
	if indexed && v != nil {
		// The viewer's rating ceiling has an indexed representation even
		// when another rule still needs the projected title.
		scanQ.Filter.MaxContentRating = tightenRating(scanQ.Filter.MaxContentRating, v.MaxContentRating)
	}
	for scanned := 0; ; {
		step := 200
		if q.PluginScanLimit > 0 {
			step = min(step, q.PluginScanLimit-scanned)
		}
		page, err := s.d.PluginLibraries.Browse(ctx, lib, scanQ, cursor, step)
		if err != nil {
			return core.Page{}, err
		}
		batch, err := s.filterPluginTitles(ctx, v, page.Items, q)
		if err != nil {
			return core.Page{}, err
		}
		if err := ctx.Err(); err != nil {
			return core.Page{}, err
		}
		for _, item := range batch {
			if needAll || (totalMatched >= offset && len(permitted) < limit) {
				permitted = append(permitted, item)
			}
			totalMatched++
		}
		if page.NextCursor == "" || len(page.Items) == 0 || page.NextCursor == cursor {
			exhausted = true
			break
		}
		scanned += len(page.Items)
		if q.PluginScanLimit > 0 && scanned >= q.PluginScanLimit {
			scanTruncated = len(permitted) < limit
			break
		}
		if !needAll && len(permitted) >= limit && (q.NoTotal || countCached || lib.Source == core.LibraryCollection || boundedTotals && totalMatched > offset+limit) {
			break
		}
		cursor = page.NextCursor
	}
	if !needAll {
		if permitted == nil {
			permitted = []core.Title{}
		}
		if countCached && !exhausted && s.projectedCountKey(ctx, v, lib, q) == countKey {
			totalMatched, exhausted = cachedTotal, true
		} else if exhausted && countKey != "" && s.projectedCountKey(ctx, v, lib, q) == countKey {
			saveTotal = true
		} else if countCached && !exhausted && !scanTruncated {
			// Admission changed across the page. Finish against the new epoch.
			return s.readPluginLibraryIndexedItems(context.WithValue(ctx, skipProjectedCountKey{}, true), v, lib, q)
		}
		return core.Page{Items: permitted, Total: totalMatched, TotalExact: exhausted, ScanTruncated: scanTruncated}, nil
	}
	return slicePluginTitles(permitted, q)
}

type pluginPlaylistPageKey struct{}

// SkipPluginPlaylistCounts reports whether this projection is needed only
// to authorize paging. The page itself will establish its continuation.
func SkipPluginPlaylistCounts(ctx context.Context) bool {
	skip, _ := ctx.Value(pluginPlaylistPageKey{}).(bool)
	return skip
}

func (s *Service) pluginChildren(ctx context.Context, v *core.User, parent core.RatingKey, q frontend.ItemQuery) (core.Page, error) {
	parentCtx := context.WithValue(core.WithNoContainerExpand(ctx), pluginPlaylistPageKey{}, true)
	piv, err := s.pluginItem(parentCtx, v, parent)
	if err != nil {
		return core.Page{}, err
	}
	_, _, homePublished := s.publishedLibrary(ctx, piv.Library)
	needsCollectionGrant := !homePublished || !v.AllowsLibrary(piv.Library.ID)
	allowedChildren := func(items []core.Title) []core.Title {
		if !needsCollectionGrant {
			return items
		}
		views := make(map[core.RatingKey]PluginItemView, len(items))
		for _, item := range items {
			views[item.Key] = PluginItemView{Title: item, Library: piv.Library}
		}
		allowed := s.allowedPluginViews(ctx, v, views, nil)
		return slices.DeleteFunc(items, func(item core.Title) bool { return !allowed[item.Key] })
	}

	if q.SuppressExpand {
		ctx = core.WithNoContainerExpand(ctx)
	}
	// Album and audiobook track/part lists naturally follow disc/track order,
	// including Jellyfin Web's Album Play query (SortBy=SortName ascending).
	// A list (a playlist) keeps its own order: the store returns its members in
	// list order, numbered by position. The default, title and index orders all
	// mean that order (apps that open it as an album ask for index or title);
	// sorting by index here would group members by their own albums.
	if piv.Title.MediaRole == core.MediaRolePlaylist &&
		(q.Sort == "" || q.Sort == core.SortIndex || (q.Sort == core.SortTitle && !q.Desc)) {
		q.Sort = ""
	} else if (piv.Title.MediaRole == core.MediaRoleAlbum || piv.Title.MBItemType == "MusicAlbum" ||
		piv.Title.MediaRole == core.MediaRoleAudiobook || piv.Title.MBItemType == "AudioBook") &&
		(q.Sort == "" || (q.Sort == core.SortTitle && !q.Desc)) {
		q.Sort = core.SortIndex
	}
	offset := max(q.Offset, 0)
	limit := q.Limit
	if limit <= 0 {
		limit = 200
	}

	if reader, ok := s.d.PluginLibraries.(interface {
		GrantedPlaylistChildren(context.Context, core.RatingKey, []core.Library, frontend.ItemQuery, string, int) (PluginBrowsePage, bool, error)
	}); ok && needsCollectionGrant {
		libs, err := s.d.PluginLibraries.Libraries(ctx)
		if err != nil {
			return core.Page{}, err
		}
		var grants []core.Library
		for _, lib := range libs {
			if lib.Source == core.LibraryCollection && lib.CollectionID > 0 && lib.PluginID == piv.Library.PluginID &&
				lib.KindKey == piv.Library.KindKey && v.AllowsLibrary(lib.ID) {
				if _, _, published := s.publishedLibrary(ctx, lib); published {
					grants = append(grants, lib)
				}
			}
		}
		query := q
		query.Filter.MaxContentRating = tightenRating(q.Filter.MaxContentRating, v.MaxContentRating)
		viewerCtx := core.WithCatalogViewer(core.WithDiscoverabilityRules(ctx), v)
		viewerCtx = context.WithValue(viewerCtx, pluginPlaylistPageKey{}, true)
		if core.ExactListingTotal(ctx) {
			viewerCtx = s.pluginProjectedBrowseContext(viewerCtx, v, piv.Library, query)
			if len(grants) > 0 && !PluginProjectedPredicate(viewerCtx, piv.Library.ID).Complete && !s.pluginPolicyPassive(v) {
				return core.Page{}, core.ErrLibraryPageUnavailable
			}
			page, handled, err := reader.GrantedPlaylistChildren(viewerCtx, parent, grants, query, "", limit)
			if handled || err != nil {
				return core.Page{Items: page.Items, Total: page.Total, TotalExact: page.TotalExact}, err
			}
		}
		batchSize := min(max(limit, 1), 200)
		if q.ChildScanLimit > 0 {
			batchSize = min(q.ChildScanLimit, 200)
		}
		fetch := func(cursor string, lim int) (PluginBrowsePage, bool, error) {
			return reader.GrantedPlaylistChildren(viewerCtx, parent, grants, query, cursor, lim)
		}
		var first PluginBrowsePage
		var handled bool
		if !core.ExactListingTotal(ctx) {
			first, handled, err = fetch("", batchSize)
		}
		if err != nil {
			return core.Page{}, err
		}
		if handled {
			read := func(prefix string, checkpoint func(int, string)) (core.Page, error) {
				page := first
				matched, scanned := 0, 0
				out := []core.Title{}
				needAll := q.Limit <= 0 || q.AdjacentTo != 0 || q.StartAt != 0
				if prefix != "" {
					cursor := ""
					if offset > 0 {
						if cached, at, ok := s.pluginCursors.floor(prefix, offset); ok {
							cursor, matched = cached, at
						}
					}
					step := min(batchSize, max(1, offset-matched+limit))
					if page, _, err = fetch(cursor, step); err != nil {
						return core.Page{}, err
					}
				}
				for {
					scanned += len(page.Items)
					batch, err := s.filterPluginTitles(ctx, v, allowedChildren(page.Items), q)
					if err != nil {
						return core.Page{}, err
					}
					for _, title := range batch {
						if needAll || (matched >= offset && len(out) < limit) {
							out = append(out, title)
						}
						matched++
					}
					if page.NextCursor == "" {
						if needAll {
							return slicePluginTitles(out, q)
						}
						return core.Page{Items: out, Total: matched, TotalExact: true}, nil
					}
					checkpoint(matched, page.NextCursor)
					if !needAll && len(out) == limit {
						return core.Page{Items: out, Total: matched + 1}, nil
					}
					if q.ChildScanLimit > 0 && scanned >= q.ChildScanLimit {
						return core.Page{Items: out, Total: matched, ScanTruncated: true}, nil
					}
					step := batchSize
					if !needAll && len(out) < limit {
						step = min(step, max(1, offset-matched+limit-len(out)))
					}
					if q.ChildScanLimit > 0 {
						step = min(step, q.ChildScanLimit-scanned)
					}
					page, _, err = fetch(page.NextCursor, step)
					if err != nil {
						return core.Page{}, err
					}
				}
			}
			if q.ChildScanLimit == 0 && q.Limit > 0 && q.AdjacentTo == 0 && q.StartAt == 0 && s.pluginPolicyPassive(v) {
				return s.readCommittedPluginPage(viewerCtx, fmt.Sprintf("granted-list:%d:%d", parent, v.ID), nil, query, read, grants...)
			}
			return read("", func(int, string) {})
		}
	}

	// Children carries no ItemQuery to the store, so its SQL page can only
	// be trusted when no viewer predicate or type/level filter would filter it in process.
	queryReader, hasQueryChildren := s.d.PluginLibraries.(PluginQueryChildrenLibraries)
	if core.ExactListingTotal(ctx) {
		if !hasQueryChildren || needsCollectionGrant {
			return core.Page{}, core.ErrLibraryPageUnavailable
		}
		ctx = core.WithCatalogViewer(ctx, v)
		if q.PluginTitleFilter == nil {
			q.PluginTitleFilter, q.Filter = core.SplitPluginTitleFilter(q.Filter)
		}
		ctx = s.pluginProjectedBrowseContext(ctx, v, piv.Library, q)
		if !PluginProjectedPredicate(ctx, piv.Library.ID).Complete && !s.pluginPolicyPassive(v) {
			return core.Page{}, core.ErrLibraryPageUnavailable
		}
		page, err := queryReader.ChildrenQuery(ctx, parent, q, "", limit)
		return core.Page{Items: page.Items, Total: page.Total, TotalExact: page.TotalExact}, err
	}
	filteredReader, hasFilteredChildren := s.d.PluginLibraries.(PluginFilteredChildrenLibraries)
	fetchChildren := func(cur string, lim int) (PluginBrowsePage, error) {
		if hasQueryChildren {
			return queryReader.ChildrenQuery(ctx, parent, q, cur, lim)
		}
		if hasFilteredChildren && (q.Level != "" || q.Role != "") {
			return filteredReader.ChildrenFiltered(ctx, parent, q.Recursive, q.Level, q.Role, cur, lim)
		}
		return s.d.PluginLibraries.Children(ctx, parent, q.Recursive, cur, lim)
	}
	levelRoleSQLReady := (q.Level == "" && q.Role == "") || hasQueryChildren || hasFilteredChildren
	timeSort := q.Sort.IsLastViewed() || q.Sort == core.SortUpdated
	indexedTime := hasQueryChildren && timeSort && !q.Recursive && !piv.Title.OrderedList
	indexedAlbum := hasQueryChildren && q.Sort == core.SortIndex && !q.Recursive &&
		(piv.Title.MediaRole == core.MediaRoleAlbum || piv.Title.MBItemType == "MusicAlbum")
	if !needsCollectionGrant && v != nil && q.ChildScanLimit == 0 && pluginQuerySQLReady(q) && levelRoleSQLReady && len(q.Types) == 0 && len(q.UnservedTypes) == 0 && len(q.ExcludedTypes) == 0 &&
		q.Watched == nil && v.MaxContentRating == "" && q.Filter.MaxContentRating == "" &&
		len(q.Filter.ExcludeKeys) == 0 && len(q.Filter.ExcludeGenres) == 0 && s.pluginPolicyPassive(v) && (q.Sort == "" || indexedTime || indexedAlbum) && q.Limit > 0 {
		return s.readCommittedPluginPage(ctx, "child:"+parent.String(), nil, q, func(prefix string, checkpoint func(int, string)) (core.Page, error) {
			cursor, curOffset, _ := s.pluginCursors.floor(prefix, offset)
			if skipper, ok := s.d.PluginLibraries.(PluginChildrenSkipper); ok && curOffset < offset {
				next, skipped, supported, err := skipper.SkipChildren(ctx, parent, q, cursor, offset-curOffset)
				if err != nil {
					return core.Page{}, err
				}
				if supported {
					if next == "" {
						return core.Page{Items: []core.Title{}, Total: curOffset + skipped, TotalExact: true}, nil
					}
					curOffset += skipped
					cursor = next
					checkpoint(curOffset, cursor)
				}
			}

			out := core.Page{Items: []core.Title{}}
			const maxChildPages = 16
			for range maxChildPages {
				remaining := limit - len(out.Items)
				skipping := curOffset < offset
				if skipping {
					remaining = offset - curOffset
				}
				page, err := fetchChildren(cursor, min(remaining, 500))
				if err != nil {
					return core.Page{}, err
				}
				curOffset += len(page.Items)
				if !skipping {
					out.Items = append(out.Items, page.Items...)
				}
				out.Total, out.TotalExact = page.Total, page.TotalExact
				if page.NextCursor == "" || page.NextCursor == cursor {
					return out, nil
				}
				cursor = page.NextCursor
				checkpoint(curOffset, cursor)
				if len(out.Items) == limit {
					return out, nil
				}
			}
			out.ScanTruncated = true
			return out, nil
		})
	}

	if q.ChildScanLimit > 0 {
		if !hasQueryChildren {
			return core.Page{}, nil
		}
		page, err := fetchChildren("", q.ChildScanLimit)
		if err != nil || page.NextCursor != "" {
			return core.Page{}, err
		}
		items, err := s.filterPluginTitles(ctx, v, allowedChildren(page.Items), q)
		if err != nil {
			return core.Page{}, err
		}
		return slicePluginTitles(items, q)
	}

	var all []core.Title
	cursor := ""
	filterQ := q
	if (hasQueryChildren || hasFilteredChildren) && (q.Level != "" || q.Role != "") {
		// Already filtered in SQL using the manifest's exact level/role mapping.
		filterQ.Level = ""
		filterQ.Role = ""
	}
	for {
		page, err := fetchChildren(cursor, 200)
		if err != nil {
			return core.Page{}, err
		}
		batch, err := s.filterPluginTitles(ctx, v, allowedChildren(page.Items), filterQ)
		if err != nil {
			return core.Page{}, err
		}
		all = append(all, batch...)
		if page.NextCursor == "" || page.NextCursor == cursor {
			break
		}
		cursor = page.NextCursor
	}
	if q.Sort.IsLastViewed() && !hasQueryChildren {
		s.sortTitlesByLastViewed(ctx, v, all, q.Desc)
	} else if timeSort {
		SortBrowseTimes(all, q)
	} else if q.Sort != "" {
		if err := s.sortTitles(ctx, all, q); err != nil {
			return core.Page{}, err
		}
	}
	return slicePluginTitles(all, q)
}

// liveSearchClientWait caps how long after a plugin live search started a
// client that cannot re-ask still waits for it.
const liveSearchClientWait = time.Second

// searchJoiningLive runs a search for a client that cannot re-ask a pending
// answer. Only Vela (state/retry) and DLNA read SearchPage.Pending, so
// Jellyfin, Emby and Plex show the first answer as final, and a plugin that
// answers in under a second was missing from it. The fast local pass
// answers first; only when it found nothing at all, and a plugin live search
// (never an AI search) is still running, does it wait for that lookup (at
// most liveSearchClientWait after it started, ending early on a newer
// keystroke or cancellation) and read the search once more.
func (s *Service) searchJoiningLive(ctx context.Context, run func(context.Context) (frontend.SearchPage, bool, error)) (frontend.SearchPage, bool, error) {
	switch s.d.Protocol {
	case "jellyfin", "emby", "plex":
	default:
		return run(ctx)
	}
	if core.SearchPendingFrom(ctx) != nil {
		// An outer search already owns the wait.
		return run(ctx)
	}
	first, pending := core.WithSearchPending(ctx)
	page, confident, err := run(first)
	if err != nil || len(page.Page.Items) > 0 || !pending.Pending() {
		return page, confident, err
	}
	if !pending.WaitLive(ctx, liveSearchClientWait) || ctx.Err() != nil {
		return page, confident, err
	}
	retry, retryConfident, retryErr := run(ctx)
	if ctx.Err() != nil {
		return page, confident, err
	}
	return retry, retryConfident, retryErr
}

func (s *Service) searchPluginLibraryPage(ctx context.Context, v *core.User, lib core.Library, query string, q frontend.ItemQuery) (frontend.SearchPage, bool, error) {
	if s.pluginTitlesHidden(v) {
		return searchWindowPage(query, nil, q, false, true), false, nil
	}
	ctx, pending := core.WithSearchPending(ctx)
	subQ := q
	subQ.Filter.Query = ""
	subQ.Offset, subQ.Limit, subQ.CountOnly = 0, pluginSearchWindow, false
	subQ.StartAt, subQ.AdjacentTo = 0, 0
	type titleRead struct {
		items []core.Title
		err   error
	}
	titles := frontend.StartSearchRead(ctx, func(ctx context.Context) titleRead {
		hits, err := s.d.PluginLibraries.Search(ctx, lib, query, subQ, pluginSearchWindow)
		if err == nil {
			hits, err = s.filterPluginTitles(ctx, v, hits, subQ)
		}
		return titleRead{hits, err}
	})
	var people <-chan titleRead
	if ppl, ok := s.d.PluginLibraries.(PluginPeopleLibraries); ok && lib.Source != core.LibraryCollection && len(subQ.Filter.Facets) == 0 && len(subQ.Filter.TabRules) == 0 && subQ.Filter.TabFallback == "" {
		people = frontend.StartSearchRead(ctx, func(ctx context.Context) titleRead {
			_, items, err := s.searchPluginPeopleInLibraries(ctx, v, []core.Library{lib}, ppl, query, subQ, 20)
			return titleRead{items, err}
		})
	}
	result := frontend.ReadSearchResult(ctx, titles)
	filtered, err := result.items, result.err
	if err != nil && ctx.Err() == nil {
		return frontend.SearchPage{}, false, err
	}
	var peopleTitles []core.Title
	if people != nil {
		result := frontend.ReadSearchResult(ctx, people)
		if errors.Is(result.err, context.Canceled) && ctx.Err() == nil {
			return frontend.SearchPage{}, false, result.err
		}
		peopleTitles = result.items
	}
	filtered = mergeRankedSearchTitles(ctx, filtered, peopleTitles)
	confident := namesTitle(query, filtered) || (len(filtered) > 0 && filtered[0].SearchScore >= pluginNamedScore)
	if q.Sort.IsLastViewed() {
		s.sortTitlesByLastViewed(ctx, v, filtered, q.Desc)
	} else if err := s.sortTitles(ctx, filtered, q); err != nil {
		return frontend.SearchPage{}, false, err
	}
	if q.Limit <= 0 {
		q.Limit = -1
	}
	catalog.RankTitleNames(query, filtered)
	page := searchWindowPage(query, filtered, q, pending.Pending(), false)
	if q.AdjacentTo != 0 || q.StartAt != 0 {
		page.Page, err = slicePluginTitles(filtered, q)
	}
	return page, confident, err
}

func (s *Service) filterPluginTitles(ctx context.Context, v *core.User, items []core.Title, q frontend.ItemQuery) ([]core.Title, error) {
	items = s.dropHiddenCopies(ctx, v, items)
	if len(items) == 0 {
		return nil, nil
	}
	if !s.pluginPolicyPassive(v) {
		ctx = s.preparePageVisibility(ctx, v, items)
	}
	var watched map[core.RatingKey]core.WatchStatus
	if q.Watched != nil {
		keys := make([]core.RatingKey, len(items))
		for i := range items {
			keys[i] = items[i].Key
		}
		var err error
		watched, err = s.d.State.GetMany(ctx, v.ID, keys)
		if err != nil {
			return nil, err
		}
	}
	// Plugin library titles are not favourites in this build: they are not in
	// the catalogue the favourites policy reads, so favouriting one is refused
	// and none is ever stored. Honour the filter directly rather than asking
	// the favourites store, whose policy check answers ErrForbidden for keys it
	// cannot resolve and would fail the whole page (Jellyfin answered 503 to
	// `Filters=IsFavorite` on a plugin library).
	if q.Favorite != nil && *q.Favorite {
		return []core.Title{}, nil
	}
	sub := q
	sub.Watched = nil
	sub.Favorite = nil
	out := make([]core.Title, 0, len(items))
	for _, t := range items {
		if v.MaxContentRating != "" && contentrating.EnforceExceeds(contentrating.EffectiveEnforcement(t.EnforcementRating, t.ContentRating, t.Adult, t.Keywords), v.MaxContentRating) {
			continue
		}
		if !TitleAllowedContext(ctx, s.d.Visibility.Policy, v, &t) {
			continue
		}
		if q.Watched != nil && (watched[t.Key].ViewCount > 0) != *q.Watched {
			continue
		}
		out = append(out, t)
	}
	return s.filterTitleCandidates(ctx, v, out, sub)
}

func slicePluginTitles(items []core.Title, q frontend.ItemQuery) (core.Page, error) {
	if q.AdjacentTo != 0 {
		return adjacentTitles(items, q)
	}
	if q.StartAt != 0 {
		return startingTitles(items, q)
	}
	total := len(items)
	start := min(max(q.Offset, 0), total)
	end := total
	if q.Limit > 0 {
		end = start + min(q.Limit, total-start)
	}
	slice := items[start:end]
	if slice == nil {
		slice = []core.Title{}
	}
	return core.Page{Items: slice, Total: total}, nil
}

func (s *Service) pluginAncestors(ctx context.Context, v *core.User, key core.RatingKey) ([]core.Title, error) {
	if _, err := s.pluginItem(core.WithNoContainerExpand(ctx), v, key); err != nil {
		return nil, err
	}
	ancestors, lib, err := s.d.PluginLibraries.Ancestors(ctx, key)
	if err != nil {
		return nil, err
	}
	out := make([]core.Title, 0, len(ancestors))
	for _, a := range ancestors {
		piv := PluginItemView{Library: lib, Title: a}
		if !s.pluginItemAllowed(ctx, v, piv) {
			return nil, core.ErrNotFound
		}
		out = append(out, a)
	}
	return out, nil
}

func (s *Service) pluginLibraryFacets(ctx context.Context, viewer *core.Viewer, lib core.Library, name string) ([]core.FacetValue, error) {
	return s.pluginLibraryFacetsAtLevel(ctx, viewer, lib, "", name)
}

func (s *Service) pluginLibraryFacetsAtLevel(ctx context.Context, viewer *core.Viewer, lib core.Library, level, name string) ([]core.FacetValue, error) {
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	if !v.AllowsLibrary(lib.ID) {
		return nil, core.ErrNotFound
	}
	if _, _, ok := s.publishedLibrary(ctx, lib); !ok {
		return nil, core.ErrNotFound
	}
	if lib.IsPluginBacked() && s.pluginTitlesHidden(v) {
		return []core.FacetValue{}, nil
	}
	var values []core.FacetValue
	if lf, ok := s.d.PluginLibraries.(PluginLevelFacetLibraries); ok && level != "" {
		values, err = lf.FacetsAtLevel(ctx, lib, level, name)
	} else {
		values, err = s.d.PluginLibraries.Facets(ctx, lib, name)
	}
	return dropBlockedGenres(values, s.blockedGenreFacet(ctx, v, lib, name), func(f core.FacetValue) string { return f.Title }), err
}

// blockedGenreFacet is the genres that a list of this facet must not name to
// the viewer, or nil when the facet lists something else.
func (s *Service) blockedGenreFacet(ctx context.Context, v *core.User, lib core.Library, facet string) []string {
	if s.d.PageExclusions == nil {
		return nil
	}
	blocked := s.d.PageExclusions(ctx, v, s.d.PluginLibraries.RootMediaType(ctx, lib)).ExcludeGenres
	kinds, ok := s.d.PluginLibraries.(interface {
		GenreFacet(context.Context, core.Library, string) bool
	})
	if len(blocked) == 0 || ok && !kinds.GenreFacet(ctx, lib, facet) {
		return nil
	}
	return blocked
}

func dropBlockedGenres[T any](values []T, blocked []string, name func(T) string) []T {
	if len(blocked) == 0 {
		return values
	}
	return slices.DeleteFunc(slices.Clone(values), func(v T) bool {
		return slices.ContainsFunc(blocked, func(genre string) bool {
			return strings.EqualFold(strings.TrimSpace(genre), strings.TrimSpace(name(v)))
		})
	})
}

func (s *Service) filterLibraryFacets(ctx context.Context, viewer *core.Viewer, lib core.Library, name string) ([]core.FacetValue, bool, error) {
	if s.d.FacetFilter == nil || s.d.PageExclusions == nil {
		return nil, false, nil
	}
	sqlFacet := sqlFacets[name]
	if sqlFacet == "" {
		return nil, false, nil
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, false, err
	}
	if !v.AllowsLibrary(lib.ID) {
		return nil, false, core.ErrNotFound
	}
	_, mt, err := s.browseLibraryScope(ctx, v, strconv.FormatInt(int64(lib.ID), 10))
	if err != nil {
		return nil, false, err
	}
	f, err := s.indexedLibraryFilter(ctx, v, lib, mt)
	if err != nil {
		return nil, false, err
	}
	if f.IncludeKeys != nil && len(f.IncludeKeys) == 0 {
		return []core.FacetValue{}, true, nil
	}
	vals, err := s.d.FacetFilter(ctx, f, sqlFacet)
	if err != nil {
		return nil, false, err
	}
	for i := range vals {
		vals[i].ID = facetID(name, vals[i].Key)
	}
	return vals, true, nil
}

func (s *Service) PluginInGlobalSearch(ctx context.Context, pluginID string) bool {
	policy, ok := s.d.PluginLibraries.(interface {
		PluginInGlobalSearch(context.Context, string) bool
	})
	return !ok || policy.PluginInGlobalSearch(ctx, pluginID)
}

func (s *Service) globalSearchViews(ctx context.Context, views []frontend.View, query string) []frontend.View {
	if strings.TrimSpace(query) == "" {
		return views
	}
	ctx = globalSearchMemo(ctx)
	return slices.DeleteFunc(views, func(view frontend.View) bool {
		return view.PluginID != "" && !s.PluginInGlobalSearch(ctx, view.PluginID)
	})
}

// GlobalSearchTitles rechecks participation for bounded, already-authorized
// candidates from cached search pages or description results.
func (s *Service) GlobalSearchTitles(ctx context.Context, titles []core.Title) []core.Title {
	if s.d.PluginLibraries == nil {
		return titles
	}
	allowed := make(map[core.LibraryID]bool)
	for _, title := range titles {
		if title.Key.IsPluginKey() {
			allowed[title.LibraryID] = false
		}
	}
	if len(allowed) == 0 {
		return titles
	}
	ctx = globalSearchMemo(ctx)
	if libs, err := s.d.PluginLibraries.Libraries(ctx); err == nil {
		for _, lib := range libs {
			if _, wanted := allowed[lib.ID]; wanted && lib.Source == core.LibraryPlugin {
				allowed[lib.ID] = s.PluginInGlobalSearch(ctx, lib.PluginID)
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(titles), func(t core.Title) bool {
		return t.Key.IsPluginKey() && !allowed[t.LibraryID]
	})
}

func globalSearchMemo(ctx context.Context) context.Context {
	if reqmemo.Active(ctx) {
		return ctx
	}
	return reqmemo.With(ctx)
}

// pluginSearchItems searches the viewer's published plugin libraries for an
// unscoped search, every library at once. Searches for a catalogue media
// class (ItemQuery.CatalogueOnly) leave plugin items out; scoped library searches
// go through readPluginLibraryItems instead. Scores are placed on the
// catalogue's scale by unscopedPluginScore; best is the highest score
// before that, on the plugin's own scale.
func (s *Service) pluginSearchItems(ctx context.Context, v *core.User, query string, q frontend.ItemQuery, window int) (items []core.Title, best float64, err error) {
	defer core.MeasureSearch(ctx, "plugins")()
	if s.d.PluginLibraries == nil || strings.TrimSpace(query) == "" || q.CatalogueOnly || s.pluginTitlesHidden(v) {
		return nil, 0, nil
	}
	libs, err := s.d.PluginLibraries.Libraries(ctx)
	if err != nil {
		return nil, 0, err
	}
	subQ := q
	subQ.Filter.Query = ""
	subQ.Offset, subQ.Limit, subQ.CountOnly = 0, window, false
	subQ.StartAt, subQ.AdjacentTo = 0, 0
	var targets []core.Library
	for _, lib := range libs {
		if !lib.IsPluginBacked() || !v.AllowsLibrary(lib.ID) || !s.PluginInGlobalSearch(ctx, lib.PluginID) {
			continue
		}
		if _, _, ok := s.publishedLibrary(ctx, lib); !ok {
			continue
		}
		targets = append(targets, lib)
	}
	type libraryRead struct {
		items []core.Title
		err   error
	}
	reads := make([]<-chan libraryRead, 0, len(targets)+1)
	for _, lib := range targets {
		reads = append(reads, frontend.StartSearchRead(ctx, func(ctx context.Context) libraryRead {
			found, err := s.d.PluginLibraries.Search(ctx, lib, query, subQ, window)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return libraryRead{err: err}
				}
				return libraryRead{}
			}
			found, err = s.filterPluginTitles(ctx, v, found, subQ)
			return libraryRead{found, err}
		}))
	}
	reads = append(reads, frontend.StartSearchRead(ctx, func(ctx context.Context) libraryRead {
		_, found, err := s.searchPluginPeopleForUser(ctx, v, query, subQ, 20)
		if !errors.Is(err, context.Canceled) {
			err = nil
		}
		return libraryRead{found, err}
	}))
	hits := make([][]core.Title, 0, len(reads))
	for _, read := range reads {
		result := frontend.ReadSearchResult(ctx, read)
		if result.err != nil && ctx.Err() == nil {
			return nil, 0, result.err
		}
		hits = append(hits, result.items)
	}
	items = mergeRankedSearchTitles(ctx, hits...)
	if len(items) > 0 {
		best = items[0].SearchScore
	}
	for i := range items {
		items[i].SearchScore = unscopedPluginScore(items[i].SearchScore)
	}
	return items, best, nil
}

// unscopedPluginScore places a plugin library's relevance (1.0 for its
// exact title, 0.90 a prefix, 0.60 a loose or cast match, plus up to 0.08
// of the plugin's own popularity) on the catalogue's scale for a search
// across every library. Plugin items carry no catalogue standing, so the
// films and series the viewer most likely meant come first: an exact or
// franchise title, a person's filmography ("tom hanks" is Tom Hanks's films
// before books called Tom Hanks), a title being typed, and a well-known
// title holding the query's words in order ("breaking bad": El Camino
// before songs called Breaking Bad). A plugin's exact title still outranks
// loose catalogue matches.
func unscopedPluginScore(score float64) float64 {
	return min(score, 1) * 0.82
}

func (s *Service) builtinNative(mt core.MediaType) string {
	if s.d.BuiltinNative != nil {
		return s.d.BuiltinNative(mt)
	}
	return string(mt)
}

func (s *Service) presentLibrary(p core.Presentations, mt core.MediaType) (core.MediaType, string, bool) {
	if s.d.LibraryPresentation == nil {
		return "", "", false
	}
	return s.d.LibraryPresentation(p, mt)
}

func (s *Service) publishedLibraryByViewID(ctx context.Context, v *core.User, viewID string) (core.Library, core.MediaType, error) {
	if s.d.PluginLibraries == nil || v == nil {
		return core.Library{}, "", core.ErrNotFound
	}
	idNum, err := strconv.ParseInt(strings.TrimSpace(viewID), 10, 64)
	if err != nil || idNum <= 0 {
		return core.Library{}, "", core.ErrNotFound
	}
	lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(idNum))
	if err != nil || !v.AllowsLibrary(lib.ID) {
		return core.Library{}, "", core.ErrNotFound
	}
	mt, _, ok := s.publishedLibrary(ctx, lib)
	if !ok {
		return core.Library{}, "", core.ErrNotFound
	}
	return lib, mt, nil
}

func (s *Service) pluginLibraryByViewID(ctx context.Context, v *core.User, viewID string) (core.Library, PluginPresentationLibraries, PluginPresentation, error) {
	lib, _, err := s.publishedLibraryByViewID(ctx, v, viewID)
	if err != nil || !lib.IsPluginBacked() {
		return core.Library{}, nil, PluginPresentation{}, core.ErrNotFound
	}
	pres, ok := s.d.PluginLibraries.(PluginPresentationLibraries)
	if !ok {
		return lib, nil, PluginPresentation{}, nil
	}
	p, _ := pres.Presentation(ctx, lib)
	return lib, pres, p, nil
}

func (s *Service) catalogueFacetQueryFilter(ctx context.Context, v *core.User, lib core.Library, mt core.MediaType) (core.Filter, bool, error) {
	base := s.libraryBrowseFilter(ctx, v, lib, core.Filter{Type: mt})
	if s.d.PageExclusions != nil {
		ex := s.d.PageExclusions(ctx, v, mt)
		if ex.Err != nil {
			return core.Filter{}, false, ex.Err
		}
		filter, fits, none := viewerBrowseFilter(base, v, ex, mt)
		if none {
			return filter, true, nil
		}
		if fits {
			return filter, false, nil
		}
	}
	if v != nil {
		base.CatalogViewerID = v.ID
		base.MaxContentRating = tightenRating(base.MaxContentRating, v.MaxContentRating)
	}
	return base, false, nil
}

// LibraryFacetBuckets implements frontend.LibraryFacetBuckets.
func (s *Service) LibraryFacetBuckets(ctx context.Context, viewer *core.Viewer, dev core.Device, viewID, field string) ([]frontend.FacetBucket, error) {
	return s.LibraryFacetBucketsAtLevel(ctx, viewer, dev, viewID, "", field)
}

// LibraryFacetBucketsAtLevel implements frontend.LibraryFacetBucketsAtLevel.
func (s *Service) LibraryFacetBucketsAtLevel(ctx context.Context, viewer *core.Viewer, _ core.Device, viewID, level, field string) ([]frontend.FacetBucket, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	lib, pres, p, err := s.pluginLibraryByViewID(ctx, v, viewID)
	if err != nil || pres == nil {
		return nil, core.ErrNotFound
	}
	declared := false
	for _, f := range p.Facets {
		if f.ID == field {
			declared = true
			break
		}
	}
	if !declared {
		return nil, core.ErrNotFound
	}
	var buckets []frontend.FacetBucket
	if lf, ok := s.d.PluginLibraries.(PluginLevelFacetLibraries); ok && level != "" {
		buckets, err = lf.FacetBucketsAtLevel(ctx, lib, level, field)
	} else {
		buckets, err = pres.FacetBuckets(ctx, lib, field)
	}
	return dropBlockedGenres(buckets, s.blockedGenreFacet(ctx, v, lib, field), func(b frontend.FacetBucket) string { return b.Label }), err
}

// LibraryFacetCollections implements frontend.LibraryFacetCollections.
func (s *Service) LibraryFacetCollections(ctx context.Context, viewer *core.Viewer, _ core.Device, viewID, field, order string, page frontend.PageQuery) (frontend.FacetCollectionPage, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.FacetCollectionPage{}, err
	}
	lib, mt, err := s.browseLibraryScope(ctx, v, viewID)
	if err != nil {
		return frontend.FacetCollectionPage{}, core.ErrNotFound
	}
	if lib.Source == core.LibraryPlugin {
		pres, ok := s.d.PluginLibraries.(PluginPresentationLibraries)
		if !ok || pres == nil {
			return frontend.FacetCollectionPage{}, core.ErrNotFound
		}
		p, _ := pres.Presentation(ctx, lib)
		declared := false
		for _, f := range p.Facets {
			if f.ID == field {
				declared = true
				break
			}
		}
		if !declared {
			return frontend.FacetCollectionPage{}, core.ErrNotFound
		}
		var out frontend.FacetCollectionPage
		if page.Level != "" {
			if lf, ok := s.d.PluginLibraries.(PluginLevelFacetLibraries); ok {
				out, err = lf.FacetCollectionsAtLevel(ctx, lib, page.Level, field, order, page.Query, page.Offset, page.Limit)
			} else {
				out, err = pres.FacetCollections(ctx, lib, field, order, page.Query, page.Offset, page.Limit)
			}
		} else {
			out, err = pres.FacetCollections(ctx, lib, field, order, page.Query, page.Offset, page.Limit)
		}
		if err != nil {
			return frontend.FacetCollectionPage{}, err
		}
		out.Items = dropBlockedGenres(out.Items, s.blockedGenreFacet(ctx, v, lib, field), func(c frontend.FacetCollection) string { return c.Name })
		publication := map[core.LibraryID]bool{lib.ID: true}
		for i := range out.Items {
			if out.Items[i].NewestItem != nil {
				piv := PluginItemView{Library: lib, Title: *out.Items[i].NewestItem}
				if !s.pluginItemAllowedCached(ctx, v, piv, publication) {
					out.Items[i].NewestItem = nil
				}
			}
		}
		return out, nil
	}

	if lib.Source == core.LibraryCollection && lib.CollectionID <= 0 {
		return frontend.FacetCollectionPage{}, nil
	}
	canonFacet, ok := core.NormalizeCatalogueTabFacet(core.TabCollections, field)
	if !ok || canonFacet == "" {
		return frontend.FacetCollectionPage{}, core.ErrNotFound
	}
	catReader, ok := s.d.Catalog.(catalogTabFacetReader)
	if !ok || catReader == nil {
		return frontend.FacetCollectionPage{}, core.ErrNotFound
	}
	filter, none, err := s.catalogueFacetQueryFilter(ctx, v, lib, mt)
	if err != nil {
		return frontend.FacetCollectionPage{}, err
	}
	if none {
		return frontend.FacetCollectionPage{Items: []frontend.FacetCollection{}}, nil
	}
	raw, err := catReader.LibraryFacetCollections(ctx, core.CatalogFacetCollectionsQuery{
		Filter:    filter,
		Facet:     canonFacet,
		Order:     order,
		Query:     page.Query,
		Offset:    page.Offset,
		Limit:     page.Limit,
		NamesOnly: page.NamesOnly,
	})
	if err != nil {
		return frontend.FacetCollectionPage{}, err
	}
	var samples []core.Title
	for _, entry := range raw.Items {
		if entry.NewestItem != nil {
			samples = append(samples, *entry.NewestItem)
		}
	}
	visible, err := s.allowTitles(ctx, v, samples)
	if err != nil {
		return frontend.FacetCollectionPage{}, err
	}
	allowed := make(map[core.RatingKey]bool, len(visible))
	for _, title := range visible {
		allowed[title.Key] = true
	}
	networkArt, _ := s.d.Collections.(interface {
		NetworkCardArtwork(context.Context, string, bool) core.NetworkCardArtwork
	})
	items := make([]frontend.FacetCollection, 0, len(raw.Items))
	for _, entry := range raw.Items {
		var newest *core.Title
		if entry.NewestItem != nil && allowed[entry.NewestItem.Key] {
			newest = entry.NewestItem
		}
		item := frontend.FacetCollection{
			ID:         entry.ID,
			Name:       entry.Name,
			ItemCount:  entry.ItemCount,
			NewestItem: newest,
		}
		if canonFacet == "network" && !page.NamesOnly && networkArt != nil {
			item.NetworkArtwork = networkArt.NetworkCardArtwork(ctx, entry.Name, true)
		}
		items = append(items, item)
	}
	return frontend.FacetCollectionPage{Items: items, More: raw.More}, nil
}

// isArtistStringFacet reports whether a plugin view facet carries artist
// credits using string/strings type (e.g. Deezer's "artists" facet) rather
// than type:"people".
func isArtistStringFacet(f frontend.ViewFacet) bool {
	if f.Type != "string" && f.Type != "strings" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(f.ID)) {
	case "artist", "artists", "album_artist", "album_artists", "albumartist", "albumartists":
		return true
	default:
		return false
	}
}

// LibraryFacetPeople implements frontend.LibraryFacetPeople.
func (s *Service) LibraryFacetPeople(ctx context.Context, viewer *core.Viewer, _ core.Device, viewID, field, order string, page frontend.PageQuery) (frontend.FacetPersonPage, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.FacetPersonPage{}, err
	}
	lib, mt, err := s.publishedLibraryByViewID(ctx, v, viewID)
	if err != nil {
		return frontend.FacetPersonPage{}, core.ErrNotFound
	}
	if lib.Source == core.LibraryPlugin {
		pres, ok := s.d.PluginLibraries.(PluginPresentationLibraries)
		if !ok || pres == nil {
			return frontend.FacetPersonPage{}, core.ErrNotFound
		}
		p, _ := pres.Presentation(ctx, lib)
		declaredPeople := false
		for _, f := range p.Facets {
			if f.ID == field && (f.Type == "people" || isArtistStringFacet(f)) {
				declaredPeople = true
				break
			}
		}
		if !declaredPeople {
			return frontend.FacetPersonPage{}, core.ErrNotFound
		}
		var raw PluginFacetPeoplePage
		if page.Level != "" {
			if lf, ok := s.d.PluginLibraries.(PluginLevelFacetLibraries); ok {
				raw, err = lf.FacetPeopleAtLevel(ctx, lib, page.Level, field, order, page.Query, page.Offset, page.Limit)
			} else {
				raw, err = pres.FacetPeople(ctx, lib, field, order, page.Query, page.Offset, page.Limit)
			}
		} else {
			raw, err = pres.FacetPeople(ctx, lib, field, order, page.Query, page.Offset, page.Limit)
		}
		if err != nil {
			return frontend.FacetPersonPage{}, err
		}
		publication := map[core.LibraryID]bool{lib.ID: true}
		items := make([]frontend.FacetPerson, 0, len(raw.Items))
		for _, entry := range raw.Items {
			if !core.IsPluginPersonID(entry.PersonID) || strings.TrimSpace(entry.Name) == "" || entry.Count <= 0 {
				continue
			}
			var artKey core.RatingKey
			var images []frontend.Image
			if entry.SampleTitle != nil {
				piv := PluginItemView{Library: lib, Title: *entry.SampleTitle}
				if s.pluginItemAllowedCached(ctx, v, piv, publication) {
					artKey = entry.SampleTitle.Key
					if entry.HasThumb {
						for _, group := range [][]core.Person{entry.SampleTitle.Cast, entry.SampleTitle.Directors, entry.SampleTitle.Writers, entry.SampleTitle.Crew} {
							for _, p := range group {
								if p.TMDB == entry.PersonID && p.ThumbPath != "" {
									images = append(images, frontend.Image{
										Kind:    frontend.ImagePerson,
										Path:    p.ThumbPath,
										Subject: "tmdb:" + strconv.FormatInt(p.TMDB, 10),
									})
									break
								}
							}
							if len(images) > 0 {
								break
							}
						}
					}
					if entry.SampleTitle.PosterPath != "" {
						images = append(images, frontend.Image{
							Kind: frontend.ImagePoster,
							Path: entry.SampleTitle.PosterPath,
						})
					}
				}
			}
			items = append(items, frontend.FacetPerson{
				Person: frontend.PersonDetail{
					ID:          personFacetID(entry.PersonID),
					Name:        entry.Name,
					TMDB:        entry.PersonID,
					ArtworkItem: artKey,
					Images:      images,
				},
				ItemCount: entry.Count,
			})
		}
		return frontend.FacetPersonPage{Items: items, Total: raw.Total, More: raw.More}, nil
	}

	canonFacet, ok := core.NormalizeCatalogueTabFacet(core.TabPeople, field)
	if !ok || canonFacet == "" {
		return frontend.FacetPersonPage{}, core.ErrNotFound
	}
	catReader, ok := s.d.Catalog.(catalogTabFacetReader)
	if !ok || catReader == nil {
		return frontend.FacetPersonPage{}, core.ErrNotFound
	}
	filter, none, err := s.catalogueFacetQueryFilter(ctx, v, lib, mt)
	if err != nil {
		return frontend.FacetPersonPage{}, err
	}
	if none {
		return frontend.FacetPersonPage{Items: []frontend.FacetPerson{}}, nil
	}
	raw, err := catReader.LibraryFacetPeople(ctx, core.CatalogFacetPeopleQuery{
		Filter: filter,
		Facet:  canonFacet,
		Order:  order,
		Query:  page.Query,
		Offset: page.Offset,
		Limit:  page.Limit,
	})
	if err != nil {
		return frontend.FacetPersonPage{}, err
	}
	items := make([]frontend.FacetPerson, 0, len(raw.Items))
	for _, entry := range raw.Items {
		if entry.PersonTMDB <= 0 || strings.TrimSpace(entry.Name) == "" || entry.ItemCount <= 0 {
			continue
		}
		items = append(items, frontend.FacetPerson{
			Person: frontend.PersonDetail{
				ID:          personFacetID(entry.PersonTMDB),
				Name:        entry.Name,
				TMDB:        entry.PersonTMDB,
				ArtworkItem: entry.SampleKey,
			},
			ItemCount: entry.ItemCount,
		})
	}
	return frontend.FacetPersonPage{Items: items, More: raw.More}, nil
}

// PluginLibraryCandidateRows builds the candidate shelves (20 items each) for a
// plugin library's Recommended tab before per-library layout policies run.
func (s *Service) PluginLibraryCandidateRows(ctx context.Context, viewer *core.Viewer, viewID, tab string) ([]frontend.Row, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v := viewer
	// The owner Designer's shared preview has no account or watch state.
	if viewer == nil || viewer.ID != 0 {
		var err error
		v, err = s.viewer(ctx, viewer)
		if err != nil {
			return nil, err
		}
	}
	result, _, _, err := s.pluginLibraryCandidateRowsForTab(ctx, v, core.Device{}, viewID, tab)
	if err != nil {
		return nil, err
	}
	return result.Rows, s.hydratePluginShelfArtwork(ctx, result.Rows)
}

type pluginShelfArtwork interface {
	HydrateShelfArtwork(context.Context, []frontend.Row) error
}

func (s *Service) hydratePluginShelfArtwork(ctx context.Context, rows []frontend.Row) error {
	if artwork, ok := s.d.PluginLibraries.(pluginShelfArtwork); ok {
		if err := artwork.HydrateShelfArtwork(ctx, rows); err != nil {
			return fmt.Errorf("read plugin shelf artwork: %w", err)
		}
	}
	return nil
}

func pluginFirstRecommendedTabID(tabs []frontend.ViewTab) string {
	for _, t := range tabs {
		if t.Kind == core.TabRecommended {
			return t.ID
		}
	}
	return ""
}

type pluginContinueScope struct {
	allow         bool
	titleMedia    core.MediaClass
	allowedLevels map[string]bool
	allowedMedia  map[core.MediaClass]bool
}

func resolvePluginContinueScope(p PluginPresentation, activeShelves []PluginShelf) pluginContinueScope {
	levelMediaOf := func(lvl string) core.MediaClass {
		if lvl != "" && p.LevelMedia != nil {
			if m, ok := p.LevelMedia[lvl]; ok && m != "" {
				return m
			}
		}
		return p.Media
	}
	isDescendantOf := func(candidate, ancestor string) bool {
		if candidate == ancestor {
			return true
		}
		cur := candidate
		for step := 0; step <= len(p.LevelParents); step++ {
			parent := p.LevelParents[cur]
			if parent == "" {
				return false
			}
			if parent == ancestor {
				return true
			}
			cur = parent
		}
		return false
	}

	allowedLevels := map[string]bool{}
	allowedMedia := map[core.MediaClass]bool{}
	addSameMediaSubtree := func(root string, media core.MediaClass) {
		if media != "" {
			allowedMedia[media] = true
		}
		if root == "" {
			return
		}
		allowedLevels[root] = true
		for lv, lvMedia := range p.LevelMedia {
			if lvMedia == media && isDescendantOf(lv, root) {
				allowedLevels[lv] = true
			}
		}
	}

	if len(activeShelves) > 0 {
		for _, sh := range activeShelves {
			lvl := sh.Level
			if lvl == "" {
				lvl = p.RootLevel
			}
			addSameMediaSubtree(lvl, levelMediaOf(lvl))
		}
	} else {
		addSameMediaSubtree(p.RootLevel, levelMediaOf(p.RootLevel))
	}

	var nonMusicMedia []core.MediaClass
	for m := range allowedMedia {
		if m != core.MediaClassMusic {
			nonMusicMedia = append(nonMusicMedia, m)
		}
	}
	allow := len(nonMusicMedia) > 0 || (len(allowedMedia) == 0 && p.Media != core.MediaClassMusic)
	titleMedia := p.Media
	if len(nonMusicMedia) == 1 {
		titleMedia = nonMusicMedia[0]
	}
	return pluginContinueScope{
		allow:         allow,
		titleMedia:    titleMedia,
		allowedLevels: allowedLevels,
		allowedMedia:  allowedMedia,
	}
}

type pluginShelfCandidatesKey struct{}
type pluginShelfPolicyKey struct{}
type pluginShelfPublicationKey struct{}
type pluginShelfRetainedOnlyKey struct{}

type pluginShelfPublication struct {
	scope string
	write bool
}

// PluginShelfPublication identifies the current viewer and tab before device
// layout, localization and watch state are applied. Those are assembled fresh.
func PluginShelfPublication(ctx context.Context) (scope string, write bool) {
	p, _ := ctx.Value(pluginShelfPublicationKey{}).(pluginShelfPublication)
	return p.scope, p.write
}

func PluginShelfRetainedOnly(ctx context.Context) bool {
	return ctx.Value(pluginShelfRetainedOnlyKey{}) != nil
}

// PluginShelfPolicy returns the viewer policy compiled by the host for shelves.
func PluginShelfPolicy(ctx context.Context) (libraryfilter.PluginTitlePolicy, bool) {
	policy, ok := ctx.Value(pluginShelfPolicyKey{}).(libraryfilter.PluginTitlePolicy)
	return policy, ok
}

// PluginShelfCandidates marks title reads whose artwork will be loaded together
// after the shelf selection.
func PluginShelfCandidates(ctx context.Context) bool {
	return ctx.Value(pluginShelfCandidatesKey{}) != nil
}

func (s *Service) pluginLibraryCandidateRowsForTab(ctx context.Context, v *core.User, dev core.Device, viewID, tabID string) (frontend.PluginShelfRows, bool, bool, error) {
	lib, pres, p, err := s.pluginLibraryByViewID(ctx, v, viewID)
	if err != nil {
		return frontend.PluginShelfRows{}, false, false, err
	}
	if lib.IsPluginBacked() && s.pluginTitlesHidden(v) {
		return frontend.PluginShelfRows{}, false, false, nil
	}
	const (
		maxCandidates = 16
		rowLimit      = 20
	)
	retainedOnly := PluginShelfRetainedOnly(ctx)
	if !retainedOnly {
		s.queueOwnerLibraryOpen(ctx, v, lib)
	}
	tabID = strings.TrimSpace(tabID)
	firstRecTabID := pluginFirstRecommendedTabID(p.Tabs)
	isDefaultTab := tabID == "" || tabID == firstRecTabID
	targetTabID := tabID
	if targetTabID == "" {
		targetTabID = firstRecTabID
	}

	var activeShelves []PluginShelf
	fromTabShelves := false
	if targetTabID != "" && len(p.TabShelves[targetTabID]) > 0 {
		activeShelves = p.TabShelves[targetTabID]
		fromTabShelves = true
	} else if len(p.Shelves) > 0 {
		activeShelves = p.Shelves
	}
	declaredShelves := len(activeShelves) > 0

	// Preserve existing row IDs ("plugin:<viewID>:shelf:<key>") when serving
	// the default recommended tab from library.shelves; per-tab shelves and
	// additional recommended tabs use stable tab-scoped row IDs
	// ("plugin:<viewID>:tab:<tabId>:shelf:<key>").
	rowPrefix := "plugin:" + viewID + ":"
	if (!isDefaultTab || fromTabShelves) && targetTabID != "" {
		rowPrefix = "plugin:" + viewID + ":tab:" + targetTabID + ":"
	}

	if v != nil && core.CatalogViewerID(ctx) == 0 {
		ctx = core.WithCatalogViewer(ctx, v)
	}
	readCtx := ctx
	if _, ok := s.d.PluginLibraries.(pluginShelfArtwork); ok {
		readCtx = context.WithValue(ctx, pluginShelfCandidatesKey{}, true)
	}
	var policy libraryfilter.PluginTitlePolicy
	if source, ok := s.d.Visibility.Policy.(interface {
		PluginTitleCataloguePolicy(*core.User) libraryfilter.PluginTitlePolicy
	}); ok {
		policy = source.PluginTitleCataloguePolicy(v)
	}
	policy.RatingCap = v.MaxContentRating
	if s.d.PageExclusions != nil {
		ex := s.d.PageExclusions(ctx, v, s.d.PluginLibraries.RootMediaType(ctx, lib))
		if ex.Err != nil {
			return frontend.PluginShelfRows{}, declaredShelves, isDefaultTab, ex.Err
		}
		policy.Movie, policy.Show = ex.Movie, ex.Television
		policy.HiddenKeys, policy.BlockedGenres = ex.Keys, ex.ExcludeGenres
		if ex.RecordingCopiesInSQL {
			policy.RecordingViewer = v.ID
			policy.HiddenKeys = nil
		}
	}
	readCtx = context.WithValue(readCtx, pluginShelfPolicyKey{}, policy)
	pending, retained := retainedOnly, false
	if v.ID > 0 {
		_, preview := ctx.Value(pluginRowsTimeKey{}).(time.Time)
		raw, _ := json.Marshal([]any{"plugin-shelf-v1", v.ID, v.UUID, v.CreatedAt, v.IsOwner,
			v.Delegated, v.PlexRestricted, v.MaxContentRating, v.AllowedLibraries, lib.ID, targetTabID})
		key := sha256.Sum256(raw)
		readCtx = context.WithValue(readCtx, pluginShelfPublicationKey{}, pluginShelfPublication{scope: hex.EncodeToString(key[:]), write: !preview && !retainedOnly})
		readCtx = core.WithHomeWorkPending(readCtx, func() {
			pending = true
			responseexpiry.From(ctx).MarkPartial()
			core.ReportHomeWorkPending(ctx)
		})
	}
	var rows []frontend.Row
	appendRow := func(id, title string, purpose frontend.RowPurpose, layout, kind string, page core.Page) {
		items := page.Items
		if len(items) == 0 || (!declaredShelves && len(rows) >= maxCandidates) {
			return
		}
		if len(items) > rowLimit {
			items = items[:rowLimit]
		}
		copied := make([]core.Title, len(items))
		copy(copied, items)
		entries := make([]frontend.RowEntry, len(copied))
		for i := range copied {
			entries[i] = frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &copied[i]}
		}
		row := frontend.Row{
			ID:      id,
			Title:   title,
			Purpose: purpose,
			Kind:    kind,
			Style:   "shelf",
			Entries: entries,
			Items:   copied,
		}
		switch kind {
		case "recentlyReleased", "recentlyAdded", "playlists", "topRated":
			row.TitleMessage = rowtext.Label(title)
		}
		// A shelf's declared look is its default; a page's look wins.
		row.Layout.Present.Layout = layout
		// Continue, Jump back in and Liked are this viewer's own titles.
		row.Layout.Present.Personal = purpose == frontend.RowContinue || purpose == core.PurposeRecentContexts || purpose == core.PurposeLiked
		rows = append(rows, row)
	}

	// 1. Continue shelf (scoped to this tab's shelf levels and media class;
	// music-only tabs and track-role items are excluded).
	contScope := resolvePluginContinueScope(p, activeShelves)
	watching := contScope.titleMedia != core.MediaClassBook &&
		contScope.titleMedia != core.MediaClassAudiobook && contScope.titleMedia != core.MediaClassPodcast
	if !retainedOnly && s.d.State != nil && contScope.allow {
		sts, err := s.d.State.InProgress(ctx, v.ID, 200)
		if err != nil {
			return frontend.PluginShelfRows{}, declaredShelves, isDefaultTab, fmt.Errorf("read plugin shelf resume state: %w", err)
		}
		if len(sts) > 0 {
			var keys []core.RatingKey
			for _, st := range sts {
				if st.Key.IsPluginKey() && state.IsInProgress(st) && (!watching || !core.ReachedWatchedThreshold(st.ViewOffset, st.Duration)) {
					keys = append(keys, st.Key)
				}
			}
			if len(keys) > 0 {
				pivs, err := s.d.PluginLibraries.ItemsMany(core.WithPluginDiscovery(readCtx), keys)
				if err != nil {
					return frontend.PluginShelfRows{}, declaredShelves, isDefaultTab, fmt.Errorf("read plugin shelf resume items: %w", err)
				}
				// Only this shelf's library participates in authorization.
				for key, piv := range pivs {
					if piv.Library.ID != lib.ID || piv.SkipContinue {
						delete(pivs, key)
					}
				}
				allowed := s.allowedPluginViews(ctx, v, pivs, nil)
				var cont []core.Title
				seenShows := map[core.RatingKey]bool{}
				for _, k := range keys {
					piv, ok := pivs[k]
					if !ok || !allowed[k] {
						continue
					}
					if len(contScope.allowedLevels) > 0 && piv.Title.KindLevel != "" && !contScope.allowedLevels[piv.Title.KindLevel] {
						continue
					}
					if len(contScope.allowedMedia) > 0 && piv.Title.MediaClass != "" && !contScope.allowedMedia[piv.Title.MediaClass] {
						continue
					}
					if show := piv.Title.EpisodeShowKey(); watching && show != 0 {
						if seenShows[show] {
							continue
						}
						seenShows[show] = true
					}
					cont = append(cont, piv.Title)
					if len(cont) >= rowLimit {
						break
					}
				}
				appendRow(rowPrefix+"continue", pluginContinueTitle(contScope.titleMedia, dev.Language), frontend.RowContinue, "", "continue", core.Page{Items: cont})
			}
		}
	}

	finish := func() (frontend.PluginShelfRows, bool, bool, error) {
		if err := ctx.Err(); err != nil {
			return frontend.PluginShelfRows{}, declaredShelves, isDefaultTab, err
		}
		if rows == nil {
			rows = []frontend.Row{}
		}
		return frontend.PluginShelfRows{Rows: rows, Pending: pending, Retained: retained}, declaredShelves, isDefaultTab, nil
	}

	// The library's own rows every page can place (Recently added, New,
	// Playlists): one LIMIT query each, batched with the declared shelves.
	type candidateQuery struct {
		id, title, kind string
		purpose         frontend.RowPurpose
		layout          string
		q               frontend.ItemQuery
	}
	generic := []candidateQuery{
		{id: rowPrefix + "released", title: "Newest", kind: "recentlyReleased", purpose: frontend.RowRecentlyReleased, q: frontend.ItemQuery{Sort: core.SortReleased, Desc: true, Limit: rowLimit, NoTotal: true, SuppressExpand: true}},
		{id: rowPrefix + "added", title: "Recently Added", kind: "recentlyAdded", purpose: frontend.RowRecentlyAdded, q: frontend.ItemQuery{Sort: core.SortAdded, Desc: true, Limit: rowLimit, NoTotal: true, SuppressExpand: true}},
	}
	if lvl := p.roleLevel(core.RolePlaylist); lvl != "" {
		generic = append(generic, candidateQuery{id: rowPrefix + "playlists", title: "Playlists", kind: "playlists", purpose: frontend.RowRecommendation,
			q: frontend.ItemQuery{Level: lvl, Sort: core.SortAdded, Desc: true, Limit: rowLimit, NoTotal: true, SuppressExpand: true}})
	}

	// Each ordered shelf reads its first page directly. The SQL adapter
	// shares ref selection and projection across the rows where possible.
	browseShelves := func(queries []candidateQuery) ([]core.Page, error) {
		batcher, canBatch := s.d.PluginLibraries.(PluginBatchBrowseLibraries)
		pages := make([]PluginBrowsePage, len(queries))
		var batch []frontend.ItemQuery
		var batchSlots []int
		for i, candidate := range queries {
			// History has its own viewer-led indexed read. Keep its errors
			// visible even for adapters that batch only catalogue orders.
			if canBatch && !candidate.q.Sort.IsLastViewed() {
				batch = append(batch, candidate.q)
				batchSlots = append(batchSlots, i)
			}
		}
		if len(batch) > 0 {
			results, err := batcher.BrowseBatch(readCtx, lib, batch)
			if err != nil {
				return nil, fmt.Errorf("browse plugin shelves: %w", err)
			}
			if len(results) != len(batch) {
				return nil, fmt.Errorf("browse plugin shelves: got %d pages for %d queries", len(results), len(batch))
			}
			for i, slot := range batchSlots {
				pages[slot] = results[i]
			}
		}
		for i, candidate := range queries {
			q := candidate.q
			if retainedOnly || canBatch && !q.Sort.IsLastViewed() {
				continue
			}
			q.Filter.MaxContentRating = policy.RatingCap
			page, err := s.d.PluginLibraries.Browse(readCtx, lib, q, "", q.Limit)
			if err != nil {
				return nil, fmt.Errorf("browse plugin shelf %s: %w", candidate.id, err)
			}
			if !canBatch {
				// The adapter already applied the level scope. Older
				// projections may omit KindLevel from otherwise valid cards.
				page.Items, err = s.filterPluginTitles(readCtx, v, page.Items, frontend.ItemQuery{})
				if err != nil {
					return nil, err
				}
			}
			pages[i] = page
		}

		results := make([]core.Page, len(pages))
		for i, page := range pages {
			results[i] = core.Page{Items: page.Items, Total: page.Total, TotalExact: page.TotalExact}
			retained = retained || page.Retained
		}
		return results, nil
	}

	// Plugin-declared shelves (tab-specific or library-level) replace the
	// auto-generated facet shelves and are not clamped to the auto
	// candidate cap.
	if declaredShelves {
		queries := make([]candidateQuery, 0, len(activeShelves)+len(generic))
		for _, sh := range activeShelves {
			sortOrder := sh.Sort
			if sortOrder == "" {
				sortOrder = core.SortReleased
			}
			desc := sh.Direction != "asc"
			q := frontend.ItemQuery{
				Level:          sh.Level,
				Sort:           sortOrder,
				Desc:           desc,
				Limit:          rowLimit,
				NoTotal:        true,
				SuppressExpand: true,
			}
			if len(sh.Filters) > 0 {
				facets := make(map[string][]string, len(sh.Filters))
				for k, vals := range sh.Filters {
					facets[k] = append([]string(nil), vals...)
				}
				q.Filter.Facets = facets
			}
			if sh.TabFilter != nil && !sh.TabFilter.IsEmpty() {
				q.Filter.TabRules, q.Filter.TabFallback = sh.TabFilter.ToPolicy("")
			}
			// Declared shelves sorted by lastViewed are viewer-history shelves
			// (e.g. "Jump back in", "Recently played"): restrict to items with
			// viewer watch history (rolled up to sh.Level) so unplayed items
			// never fill the shelf and it hides cleanly when empty.
			if sortOrder.IsLastViewed() {
				q.PluginViewerHistoryOnly = !rulesHaveViewerCondition(q.Filter.TabRules)
				q.Filter.TabRules, q.Filter.TabFallback = requireViewerHistoryPolicy(q.Filter.TabRules, q.Filter.TabFallback)
			}
			title := extend.ResolvePluginRowTitle(sh.Key, sh.Label, nil)
			purpose := sh.Purpose
			if purpose == "" {
				purpose = frontend.RowRecommendation
			}
			queries = append(queries, candidateQuery{id: rowPrefix + "shelf:" + sh.Key, title: title, kind: "shelf", purpose: purpose, layout: sh.Layout, q: q})
		}
		// The library's own rows read first and show after the shelves.
		queries = append(append([]candidateQuery(nil), generic...), queries...)

		results, err := browseShelves(queries)
		if err != nil {
			return frontend.PluginShelfRows{}, true, isDefaultTab, err
		}
		for i := range queries {
			idx := (i + len(generic)) % len(queries) // shelves, then the library's own rows
			cq := queries[idx]
			appendRow(cq.id, cq.title, cq.purpose, cq.layout, cq.kind, results[idx])
			if n := len(rows); n > 0 && rows[n-1].ID == cq.id && cq.q.Sort.IsLastViewed() {
				// A viewer-history shelf (Recently played) is personal too.
				rows[n-1].Layout.Present.Personal = true
			}
		}
		return finish()
	}

	// Newest, Recently Added, Playlists, and the optional Top Rated shelf.
	if slices.Contains(p.Sorts, "rating") && len(rows)+len(generic) < maxCandidates {
		generic = append(generic, candidateQuery{id: rowPrefix + "rating", title: "Top Rated", purpose: frontend.RowRecommendation, kind: "topRated",
			q: frontend.ItemQuery{Sort: core.SortRating, Desc: true, Limit: rowLimit, SuppressExpand: true, NoTotal: true}})
	}
	// 5. Facet shelves: a few from the first declared facet, then a few from
	// the next non-people string facet (such as genres or tags). Buckets come
	// from the precomputed facet tallies behind FacetBuckets; each facet's
	// largest buckets form a small pool and the day's shelves are picked from
	// that pool by a per-library daily seed (see dailyFacetPool), so the
	// shelves rotate daily and equal-size buckets never fall back to A-Z.
	// Probing stays bounded per facet so viewer restrictions never walk
	// hundreds of buckets.
	queries := generic
	facetEnds := make([]int, 0, 2)
	if pres != nil && len(p.Facets) > 0 && len(rows) < maxCandidates {
		now := s.pluginRowsNow(ctx)
		day := now.Local().Format("2006-01-02")
		shelfFacets := []frontend.ViewFacet{p.Facets[0]}
		if facet, ok := nextNonPeopleStringFacet(p.Facets); ok {
			shelfFacets = append(shelfFacets, facet)
		}
		for _, facet := range shelfFacets {
			var buckets []frontend.FacetBucket
			var bErr error
			if index, ok := pres.(interface {
				ShelfFacetBuckets(context.Context, core.Library, string, int) ([]frontend.FacetBucket, error)
			}); ok {
				// Keep the established tie-rotation input for large text facets.
				buckets, bErr = index.ShelfFacetBuckets(ctx, lib, facet.ID, 400)
			} else {
				buckets, bErr = pres.FacetBuckets(ctx, lib, facet.ID)
			}
			if bErr != nil {
				return frontend.PluginShelfRows{}, false, isDefaultTab, fmt.Errorf("read plugin shelf facet %s: %w", facet.ID, bErr)
			}
			pool := dailyFacetPool(buckets, lib.ID, facet.ID, day, pluginFacetPoolSize)
			pool = pool[:min(len(pool), pluginFacetProbes)]
			for _, b := range pool {
				title := b.Label
				if isOriginFacetKey(facet.ID) {
					title = "From " + b.Label
				}
				queries = append(queries, candidateQuery{
					id: rowPrefix + "facet:" + facet.ID + ":" + b.ID, title: title, purpose: frontend.RowRecommendation, kind: "facet",
					q: frontend.ItemQuery{
						Sort: core.SortReleased, Desc: true, Limit: rowLimit, NoTotal: true, SuppressExpand: true,
						Filter: core.Filter{Facets: map[string][]string{facet.ID: {b.ID}}},
					},
				})
			}
			facetEnds = append(facetEnds, len(queries))
		}
	}
	// A single batch shares catalogue checks and title counts for the
	// library's standard shelves and both bounded facet pools.
	pages, err := browseShelves(queries)
	if err != nil {
		return frontend.PluginShelfRows{}, false, isDefaultTab, err
	}
	for i, cq := range generic {
		appendRow(cq.id, cq.title, cq.purpose, cq.layout, cq.kind, pages[i])
	}
	start := len(generic)
	for _, end := range facetEnds {
		added := 0
		for i := start; i < end && added < pluginFacetShelves && len(rows) < maxCandidates; i++ {
			if len(pages[i].Items) > 0 {
				candidate := queries[i]
				appendRow(candidate.id, candidate.title, candidate.purpose, candidate.layout, candidate.kind, pages[i])
				added++
			}
		}
		start = end
	}
	return finish()
}

// PluginLibraryRows implements frontend.PluginLibraryRowsReader: the plugin
// library's candidate shelves for tab, arranged by the Recommendations page
// "library:<id>/<tab>" exactly like a catalogue library's page, with
// placement, length, Look and the page's Hide watched
// applied. tab "" is the first rows tab.
func (s *Service) PluginLibraryRows(ctx context.Context, viewer *core.Viewer, dev core.Device, viewID, tab string) (frontend.PluginShelfRows, error) {
	return s.PluginLibraryRowsAt(ctx, viewer, dev, viewID, tab, time.Time{})
}

func (s *Service) PluginLibraryRetainedRows(ctx context.Context, viewer *core.Viewer, dev core.Device, viewID, tab string) (frontend.PluginShelfRows, error) {
	return s.PluginLibraryRowsAt(context.WithValue(ctx, pluginShelfRetainedOnlyKey{}, true), viewer, dev, viewID, tab, time.Time{})
}

type pluginRowsTimeKey struct{}

func (s *Service) pluginRowsNow(ctx context.Context) time.Time {
	if at, ok := ctx.Value(pluginRowsTimeKey{}).(time.Time); ok {
		return at
	}
	if s.d.Now != nil {
		return s.d.Now()
	}
	return time.Now()
}

// PluginLibraryRowsAt uses the same plugin tab assembly for a console preview
// at a chosen time and for an app visit.
func (s *Service) PluginLibraryRowsAt(ctx context.Context, viewer *core.Viewer, dev core.Device, viewID, tab string, at time.Time) (frontend.PluginShelfRows, error) {
	if !at.IsZero() {
		ctx = context.WithValue(ctx, pluginRowsTimeKey{}, at)
	}

	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.PluginShelfRows{}, err
	}
	result, _, isDefaultTab, err := s.pluginLibraryCandidateRowsForTab(ctx, v, dev, viewID, tab)
	if err != nil {
		return frontend.PluginShelfRows{}, err
	}
	result.Rows = filterOfferedRows(result.Rows, s.d.RowOffered)
	if s.d.Layout == nil {
		if err := s.hydratePluginShelfArtwork(ctx, result.Rows); err != nil {
			return frontend.PluginShelfRows{}, err
		}
		return result, nil
	}
	if isDefaultTab {
		tab = ""
	}
	id, _ := strconv.Atoi(viewID)
	now := s.pluginRowsNow(ctx)
	hc := core.NewHubContext(now.Local(), dev.Product, dev.Platform, dev.DeviceName)
	req := frontend.RowRequest{
		Viewer:    v,
		Device:    dev,
		Placement: frontend.PlacementLibrary,
		ViewID:    viewID,
		Tab:       strings.TrimSpace(tab),
	}
	sit := core.HomeSituation{
		LibraryID: id,
		Device:    hc.Device,
		Daypart:   hc.Daypart,
		Weekend:   hc.Weekend,
		Now:       hc.Now,
		Product:   dev.Product,
		Platform:  dev.Platform,
		ClientID:  dev.ID,
	}
	sit.TitlesWatched = s.titlesWatched
	arranged, err := LayoutRows(ctx, s.d.Layout, nil, req, sit, result.Rows)
	if err != nil {
		return frontend.PluginShelfRows{}, err
	}
	if err := s.hydratePluginShelfArtwork(ctx, arranged); err != nil {
		return frontend.PluginShelfRows{}, err
	}
	result.Rows = arranged
	return result, nil
}

const (
	// pluginFacetPoolSize caps how many of a facet's largest buckets are
	// eligible for a day's Recommended shelves.
	pluginFacetPoolSize = 24
	// pluginFacetShelves caps the shelves taken from one facet.
	pluginFacetShelves = 4
	// pluginFacetProbes caps bucket probes per facet, so buckets emptied by
	// viewer restrictions are skipped without walking the whole pool.
	pluginFacetProbes = 12
)

// dailyFacetPool returns up to poolSize of the largest buckets in the order
// they should be probed for shelves on day (a "2006-01-02" date). The pool is
// formed by bucket count, with a hash of (library, day, facet, bucket)
// breaking count ties, and the pool itself is ordered by that same hash. The
// result is stable within a day, differs between libraries, rotates daily,
// and never depends on bucket labels, so many equal-size buckets (such as
// developers with similar catalogue sizes) are not always won by the labels
// that sort first.
func dailyFacetPool(buckets []frontend.FacetBucket, libID core.LibraryID, facetID, day string, poolSize int) []frontend.FacetBucket {
	if len(buckets) == 0 || poolSize <= 0 {
		return nil
	}
	type keyed struct {
		bucket frontend.FacetBucket
		key    string
	}
	keyedBuckets := make([]keyed, len(buckets))
	for i, b := range buckets {
		id := b.ID
		if id == "" {
			id = b.Label
		}
		sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%s|%s", int64(libID), day, facetID, id)))
		keyedBuckets[i] = keyed{bucket: b, key: hex.EncodeToString(sum[:])}
	}
	sort.SliceStable(keyedBuckets, func(i, j int) bool {
		if keyedBuckets[i].bucket.Count != keyedBuckets[j].bucket.Count {
			return keyedBuckets[i].bucket.Count > keyedBuckets[j].bucket.Count
		}
		return keyedBuckets[i].key < keyedBuckets[j].key
	})
	if len(keyedBuckets) > poolSize {
		keyedBuckets = keyedBuckets[:poolSize]
	}
	sort.SliceStable(keyedBuckets, func(i, j int) bool {
		return keyedBuckets[i].key < keyedBuckets[j].key
	})
	out := make([]frontend.FacetBucket, len(keyedBuckets))
	for i, k := range keyedBuckets {
		out[i] = k.bucket
	}
	return out
}

// nextNonPeopleStringFacet returns the first facet after facets[0] whose type
// is a string list (genres, tags and similar), skipping people and
// numeric/date facets whose buckets would not read as shelves.
func nextNonPeopleStringFacet(facets []frontend.ViewFacet) (frontend.ViewFacet, bool) {
	if len(facets) < 2 {
		return frontend.ViewFacet{}, false
	}
	for _, facet := range facets[1:] {
		if facet.Type == "strings" || facet.Type == "string" {
			return facet, true
		}
	}
	return frontend.ViewFacet{}, false
}

func isOriginFacetKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "developer", "developers", "publisher", "publishers", "channel", "channels", "network", "networks", "author", "authors":
		return true
	default:
		return false
	}
}

func rulesHaveViewerCondition(rules []core.LibraryExclusion) bool {
	for _, g := range rules {
		for _, r := range g.Rules {
			if r.Field == "viewer" {
				return true
			}
		}
	}
	return false
}

// requireViewerHistoryPolicy ensures a declared sort:lastViewed shelf only
// returns items with viewer watch history (rolled up across container levels),
// unless the shelf's tab filter already specifies a viewer condition.
func requireViewerHistoryPolicy(rules []core.LibraryExclusion, fallback string) ([]core.LibraryExclusion, string) {
	if rulesHaveViewerCondition(rules) {
		return rules, fallback
	}
	historyCond := core.CollectionRule{
		Field: "viewer",
		Op:    "is",
		Value: json.RawMessage(`{"history":true}`),
	}
	if len(rules) == 0 && fallback == "" {
		return []core.LibraryExclusion{{
			Action:    "show",
			MediaType: "mixed",
			Match:     "all",
			Rules:     []core.CollectionRule{historyCond},
		}}, "hide"
	}
	if len(rules) == 1 && rules[0].Action == "show" && rules[0].Match != "any" && fallback == "hide" {
		g := rules[0]
		g.Rules = append(append([]core.CollectionRule(nil), g.Rules...), historyCond)
		return []core.LibraryExclusion{g}, "hide"
	}
	notHistory := core.LibraryExclusion{
		Action:    "hide",
		MediaType: "mixed",
		Match:     "all",
		Rules: []core.CollectionRule{{
			Field: "viewer",
			Op:    "isNot",
			Value: json.RawMessage(`{"history":true}`),
		}},
	}
	out := make([]core.LibraryExclusion, 0, len(rules)+1)
	out = append(out, notHistory)
	out = append(out, rules...)
	return out, fallback
}
