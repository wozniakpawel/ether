package core

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Recommendations pages (design: rows-redesign). A page is a place that
// shows rows: Home, or one rows tab of a library (a TabRecommended tab). A
// row is a source (what fills it), a scope (which libraries it draws from),
// a look and a placement. Collections are content only; where they show is
// a row on a page.

// PageKey names a page: "home", or "library:<id>/<tab>".
type PageKey string

// PageHome is every app's Home.
const PageHome PageKey = "home"

// LibraryPage returns the key of a library's rows tab.
func LibraryPage(id LibraryID, tab string) PageKey {
	return PageKey("library:" + strconv.FormatInt(int64(id), 10) + "/" + tab)
}

var libraryPageKey = regexp.MustCompile(`^library:([1-9][0-9]*)/([a-z0-9][a-z0-9_-]{0,63})$`)

// Library returns the library id and tab key of a library page.
func (k PageKey) Library() (LibraryID, string, bool) {
	m := libraryPageKey.FindStringSubmatch(string(k))
	if m == nil {
		return 0, "", false
	}
	id, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, "", false
	}
	return LibraryID(id), m[2], true
}

// Valid reports whether k is "home" or a well-formed library page key.
func (k PageKey) Valid() bool {
	if k == PageHome {
		return true
	}
	_, _, ok := k.Library()
	return ok
}

// RowPage is one page's rows and settings, as the owner saves it.
type RowPage struct {
	Key       PageKey `json:"key"`
	ListOrder bool    `json:"listOrder,omitempty"`

	// OnlyFixed limits the page to fixed rows.
	OnlyFixed *bool `json:"onlyFixed,omitempty"`
	// Tuning shapes how Ether chooses rows and titles.
	Tuning *PageTuning `json:"tuning,omitempty"`
	// SkipHome keeps titles the viewer's Home leads with off a library
	// page. Nil means on.
	SkipHome *bool `json:"skipHome,omitempty"`
	// Rows are in the owner's order.
	Rows []Row `json:"rows"`
	// ExcludedPicks prevents removed suggestions from filling another slot.
	ExcludedPicks []PagePickExclusion `json:"excludedPicks,omitempty"`
	// Variants are "changes just for <viewer>".
	Variants []PageVariant `json:"variants,omitempty"`
	// Offered lists plugin sources (surfaces, a new plugin library's shelves)
	// already added once, so an owner's later removal sticks.
	Offered []string `json:"offered,omitempty"`
	// ScopeRevisions records the last save of each independently edited variant.
	ScopeRevisions map[int64]int64 `json:"scopeRevisions,omitempty"`
	// ScopeBaseRevision is the last whole-page write.
	ScopeBaseRevision int64 `json:"scopeBaseRevision,omitempty"`
	// Revision increments on every save (optimistic concurrency).
	Revision  int64     `json:"revision"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

// PageTuning is the owner's three dials, each 0..1; nil fields are 0.5.
type PageTuning struct {
	// Discovery: 0 sticks to proven favourites, 1 explores new territory.
	Discovery *float64 `json:"discovery,omitempty"`
	// Freshness: 0 favours timeless picks, 1 favours new and trending.
	Freshness *float64 `json:"freshness,omitempty"`
	// Variety: 0 keeps rows focused, 1 spreads across genres, eras and moods.
	Variety *float64 `json:"variety,omitempty"`
}

// PagePickExclusion removes an automatic pick from the page's candidate pool.
// Viewer zero applies the exclusion to everyone.
type PagePickExclusion struct {
	Hub    string    `json:"hub"`
	Source RowSource `json:"source"`
	Viewer int64     `json:"viewer,omitempty"`
}

// Row is one line on a page.
type Row struct {
	// ID is server-assigned ("r" + 8 base-32 characters) and stable.
	ID     string    `json:"id"`
	Source RowSource `json:"source"`
	Scope  RowScope  `json:"scope"`
	// PickedHub binds a moved recommendation to its original producer.
	PickedHub string `json:"pickedHub,omitempty"`
	// Name is the owner's title; "{library}" becomes each library's name.
	// Empty means the source's own title.
	Name      string       `json:"name,omitempty"`
	Look      RowLook      `json:"look"`
	Placement RowPlacement `json:"placement"`
	// CollectionPage is set only on collection-card rows that open as a page.
	CollectionPage *CollectionPageLayout `json:"collectionPage,omitempty"`
}

type CollectionPageLayout struct {
	Rows []CollectionPageRow `json:"rows"`
}

type CollectionPageRow struct {
	ID     string    `json:"id"`
	Name   string    `json:"name,omitempty"`
	Source RowSource `json:"source"`
}

// RowSource is what fills a row: a registered source kind and its
// parameters (validated against the kind's declared parameters).
type RowSource struct {
	CollectionID string            `json:"collectionId,omitempty"`
	Kind         string            `json:"kind"`
	Params       map[string]string `json:"params,omitempty"`
	Seasonal     *SeasonalConfig   `json:"seasonal,omitempty"`
}

// RowSourceCollection uses a saved collection as its source.
const RowSourceCollection = "collection"

// ReferencesCollection reports whether either stored collection reference matches.
func (s RowSource) ReferencesCollection(matches func(string) bool) bool {
	return s.CollectionID != "" && matches(s.CollectionID) ||
		s.Kind == RowSourceCollection && s.Param("collection", "") != "" && matches(s.Params["collection"])
}

// Param returns a parameter value, or def when unset.
func (s RowSource) Param(key, def string) string {
	if v := s.Params[key]; v != "" {
		return v
	}
	return def
}

// MaxPageRows is the maximum number of rows displayed on a page.
const MaxPageRows = 50

// MaxRowsPerLibraryRow caps a "one row per library" fan-out (owner decision).
const MaxRowsPerLibraryRow = 6

// RowScope is the libraries a row draws from.
type RowScope struct {
	// Libraries empty means the page's library on a library page, or every
	// library the viewer can see that the source supports on Home.
	Libraries []LibraryID `json:"libraries,omitempty"`
	// PerLibrary makes one row per library (at most MaxRowsPerLibraryRow),
	// kept together, instead of one combined row.
	PerLibrary bool `json:"perLibrary,omitempty"`
}

// Row look values.
const (
	RowStyleStandard = "standard"
	RowStyleHero     = "hero"
	RowStyleWide     = "wide"
	RowStyleTiles    = "tiles"
	RowStyleTracks   = "tracks"

	CardRound = "round"
)

// RowLook is how a row draws. Empty values follow the source and library.
type RowLook struct {
	// Style is "" (the source's default), standard, hero, wide, tiles or tracks.
	Style string `json:"style,omitempty"`
	// Card is "" (follows the library), poster, landscape, square or round.
	Card        string `json:"card,omitempty"`
	HideWatched bool   `json:"hideWatched,omitempty"`
	// Numbered, Trailer and EpisodeCount: nil follows the source.
	Numbered     *bool `json:"numbered,omitempty"`
	Trailer      *bool `json:"trailer,omitempty"`
	EpisodeCount *bool `json:"episodeCount,omitempty"`
	// SkipRepeats leaves out titles other rows on the page already show.
	SkipRepeats bool `json:"skipRepeats,omitempty"`
	// BannerSource applies to the featured banner. Empty follows the default.
	BannerSource string `json:"bannerSource,omitempty"`
	// CleanBackdrop skips logo/title compositing on wide cards.
	CleanBackdrop bool `json:"cleanBackdrop,omitempty"`
}

// ValidRowStyle reports whether s is a row style an owner may choose.
func ValidRowStyle(s string) bool {
	switch s {
	case "", RowStyleStandard, RowStyleHero, RowStyleWide, RowStyleTiles, RowStyleTracks:
		return true
	}
	return false
}

// Placement modes.
const (
	PlacementPinned = "pinned"
	PlacementAuto   = "auto"
	PlacementHide   = "hide"
)

// RowPlacement is where, when and for whom a row shows.
type RowPlacement struct {
	// Mode is pinned, auto (unpinned) or hide. A row hidden on the page is
	// hidden for everyone, except a viewer whose own placement shows it.
	Mode string `json:"mode"`
	// Position is the 1-based slot of a pinned row.
	Position int       `json:"position,omitempty"`
	When     *Schedule `json:"when,omitempty"`
	Audience Audience  `json:"audience"`
	// More options for unpinned rows.
	NotAbove    int `json:"notAbove,omitempty"`
	NotBelow    int `json:"notBelow,omitempty"`
	DaysPerWeek int `json:"daysPerWeek,omitempty"`
	// Priority is -1 (lower), 0 or +1 (higher).
	Priority int `json:"priority,omitempty"`
}

// Audience modes.
const (
	AudienceEveryone = "everyone"
	AudienceOnly     = "only"
	AudienceExcept   = "except"
)

// Audience is who sees a row.
type Audience struct {
	Mode    string  `json:"mode,omitempty"`
	Viewers []int64 `json:"viewers,omitempty"`
}

// Includes reports whether the viewer sees the row (0 is the typical viewer,
// who is in "everyone" and "except" audiences only).
func (a Audience) Includes(viewer int64) bool {
	switch a.Mode {
	case AudienceOnly:
		return slices.Contains(a.Viewers, viewer)
	case AudienceExcept:
		return !slices.Contains(a.Viewers, viewer)
	}
	return true
}

// PageVariant is "changes just for <viewer>": Look and Placement overrides
// of rows on the page.
type PageVariant struct {
	Viewer    int64         `json:"viewer"`
	OnlyFixed *bool         `json:"onlyFixed,omitempty"`
	Rows      []RowOverride `json:"rows"`
}

// RowOverride replaces a row's Look and/or Placement for one viewer.
type RowOverride struct {
	// Hub binds a placement to an automatic row without adding a new producer.
	// List-order pages allow viewer positions on automatic rows as well as hides.
	Hub       string        `json:"hub,omitempty"`
	Row       string        `json:"row,omitempty"`
	Look      *RowLook      `json:"look,omitempty"`
	Placement *RowPlacement `json:"placement,omitempty"`
}

// VariantFor returns the viewer's variant, or nil.
func (p *RowPage) VariantFor(viewer int64) *PageVariant {
	if p == nil || viewer == 0 {
		return nil
	}
	for i := range p.Variants {
		if p.Variants[i].Viewer == viewer {
			return &p.Variants[i]
		}
	}
	return nil
}

// RowByID returns the page row with id, or nil.
func (p *RowPage) RowByID(id string) *Row {
	if p == nil {
		return nil
	}
	for i := range p.Rows {
		if p.Rows[i].ID == id {
			return &p.Rows[i]
		}
	}
	return nil
}

var rowIDPattern = regexp.MustCompile(`^r[a-z0-9]{8}$`)

// ValidRowID reports whether id is a server-assigned row id.
func ValidRowID(id string) bool { return rowIDPattern.MatchString(id) }

// ValidateStructure checks a page's shape: modes, positions, looks,
// schedules and audiences. Source kinds and parameters are checked
// by the source registry (internal/personalize).
func (p *RowPage) ValidateStructure() error {
	if !p.Key.Valid() {
		return fmt.Errorf("key: %q is not home or library:<id>/<tab>", p.Key)
	}
	if err := p.Tuning.validate(); err != nil {
		return err
	}
	seen := map[string]bool{}
	seasonal := false
	for i, r := range p.Rows {
		if r.Source.Kind == RowSourceSeasonal {
			if p.Key != PageHome || seasonal || r.PickedHub != "" || r.Source.CollectionID != "" {
				return fmt.Errorf("rows[%d]: add one Seasonal row on Home", i)
			}
			seasonal = true
			if err := r.Source.Seasonal.Validate(); err != nil {
				return fmt.Errorf("rows[%d].source.seasonal: %w", i, err)
			}
		} else if r.Source.Seasonal != nil {
			return fmt.Errorf("rows[%d]: holiday choices belong to a Seasonal row", i)
		}
		if !ValidRowID(r.ID) || seen[r.ID] {
			return fmt.Errorf("rows[%d]: id %q is missing, malformed or repeated", i, r.ID)
		}
		seen[r.ID] = true
		if strings.TrimSpace(r.Source.Kind) == "" {
			return fmt.Errorf("rows[%d]: source is required", i)
		}
		if len(r.PickedHub) > 256 {
			return fmt.Errorf("rows[%d]: invalid hub id", i)
		}
		if r.PickedHub == "" && len(r.Name) > 80 {
			return fmt.Errorf("rows[%d]: name is longer than 80 characters", i)
		}
		if len(r.Scope.Libraries) > 50 {
			return fmt.Errorf("rows[%d]: too many libraries", i)
		}
		if err := r.Look.validate(); err != nil {
			return fmt.Errorf("rows[%d]: %w", i, err)
		}
		if err := r.Placement.validate(max(50, len(p.Rows))); err != nil {
			return fmt.Errorf("rows[%d]: %w", i, err)
		}
	}
	for _, pick := range p.ExcludedPicks {
		if pick.Viewer < 0 || pick.Source.Kind == "" || len(pick.Hub) == 0 || len(pick.Hub) > 256 {
			return fmt.Errorf("excludedPicks: invalid hub id")
		}
	}
	viewers := map[int64]bool{}
	for i, v := range p.Variants {
		if v.Viewer <= 0 || viewers[v.Viewer] {
			return fmt.Errorf("variants[%d]: viewer is missing or repeated", i)
		}
		viewers[v.Viewer] = true
		hubs := map[string]bool{}
		for j, o := range v.Rows {
			if o.Hub != "" {
				if o.Row != "" || len(o.Hub) > 256 || hubs[o.Hub] || o.Look != nil || o.Placement == nil ||
					(o.Placement.Mode != PlacementHide && !(p.ListOrder && o.Placement.Mode == PlacementPinned)) {
					return fmt.Errorf("variants[%d].rows[%d]: invalid viewer placement", i, j)
				}
				hubs[o.Hub] = true
			} else if !seen[o.Row] {
				return fmt.Errorf("variants[%d].rows[%d]: row %q is not on the page", i, j, o.Row)
			}
			if o.Look != nil {
				if err := o.Look.validate(); err != nil {
					return fmt.Errorf("variants[%d].rows[%d]: %w", i, j, err)
				}
			}
			if o.Placement != nil {
				if err := o.Placement.validate(max(50, len(p.Rows))); err != nil {
					return fmt.Errorf("variants[%d].rows[%d]: %w", i, j, err)
				}
			}
		}
	}
	return nil
}

func (t *PageTuning) validate() error {
	if t == nil {
		return nil
	}
	for _, v := range []*float64{t.Discovery, t.Freshness, t.Variety} {
		if v != nil && (*v < 0 || *v > 1) {
			return fmt.Errorf("tuning: dials must be 0 to 1")
		}
	}
	return nil
}

func (l RowLook) validate() error {
	switch l.BannerSource {
	case "", BannerVisibleRows, BannerFirstRow:
	default:
		return fmt.Errorf("look: bannerSource must be visible-rows or first-row")
	}
	if !ValidRowStyle(l.Style) {
		return fmt.Errorf("look: style must be standard, hero, wide, tiles or tracks")
	}
	switch l.Card {
	case "", CardPoster, CardLandscape, CardSquare, CardRound:
	default:
		return fmt.Errorf("look: card must be poster, landscape, square or round")
	}
	return nil
}

func (pl RowPlacement) validate(maxPin int) error {
	if pl.Mode != PlacementPinned && pl.Mode != PlacementAuto && pl.Mode != PlacementHide {
		return fmt.Errorf("placement: choose pinned, unpinned or hidden")
	}
	if pl.Mode == PlacementPinned && (pl.Position < 1 || pl.Position > maxPin) {
		return fmt.Errorf("placement: a pinned row needs a position from 1 to %d", maxPin)
	}
	if pl.Mode != PlacementPinned && pl.Position != 0 {
		return fmt.Errorf("placement: only a pinned row has a position")
	}
	if err := pl.When.Validate(); err != nil {
		return fmt.Errorf("when: %w", err)
	}
	switch pl.Audience.Mode {
	case "", AudienceEveryone:
		if len(pl.Audience.Viewers) > 0 {
			return fmt.Errorf("audience: everyone takes no viewers")
		}
	case AudienceOnly, AudienceExcept:
		if len(pl.Audience.Viewers) == 0 {
			return fmt.Errorf("audience: choose at least one viewer")
		}
	default:
		return fmt.Errorf("audience: mode must be everyone, only or except")
	}
	if pl.NotAbove < 0 || pl.NotBelow < 0 || pl.NotAbove > 50 || pl.NotBelow > 50 || (pl.NotAbove > 0 && pl.NotBelow > 0 && pl.NotBelow < pl.NotAbove) {
		return fmt.Errorf("placement: never above / below positions don't fit together")
	}
	if pl.DaysPerWeek < 0 || pl.DaysPerWeek > 6 {
		return fmt.Errorf("placement: days a week must be 1 to 6")
	}
	if pl.Priority < -1 || pl.Priority > 1 {
		return fmt.Errorf("placement: priority must be lower, normal or higher")
	}
	return nil
}

// RowLayer says which layer a served row's placement came from (previews).
const (
	RowLayerEveryone = "everyone"
	RowLayerViewer   = "viewer"
	RowLayerEther    = "ether"
)

// NormalizePins places each page pin in its actual list slot. Automatic rows
// fill the open slots in their previous order. Viewer overrides keep their
// own positions because they do not change the shared list.
func (p *RowPage) NormalizePins() {
	var banners []Row
	bannerIDs := map[string]bool{}
	shelves := p.Rows[:0]
	for _, row := range p.Rows {
		if row.Source.Kind == RowSourceFeaturedBanner {
			row.Placement = bannerPlacement(row.Placement)
			bannerIDs[row.ID] = true
			banners = append(banners, row)
		} else {
			shelves = append(shelves, row)
		}
	}
	p.Rows = shelves
	type pin struct {
		pl    *RowPlacement
		order int
	}
	settle := func(pins []pin) {
		groups := map[string][]pin{}
		var keys []string
		for _, x := range pins {
			a := x.pl.Audience
			if a.Mode == "" {
				a.Mode = AudienceEveryone
			}
			if len(a.Viewers) == 0 {
				a.Viewers = nil
			}
			sig, _ := json.Marshal(struct {
				A Audience
				W *Schedule
			}{a, x.pl.When})
			k := string(sig)
			if _, ok := groups[k]; !ok {
				keys = append(keys, k)
			}
			groups[k] = append(groups[k], x)
		}
		for _, k := range keys {
			g := groups[k]
			slices.SortStableFunc(g, func(a, b pin) int {
				if a.pl.Position != b.pl.Position {
					return a.pl.Position - b.pl.Position
				}
				return a.order - b.order
			})
			last := 0
			for _, x := range g {
				if x.pl.Position <= last {
					if last >= max(50, len(p.Rows)) {
						x.pl.Mode, x.pl.Position = PlacementAuto, 0
						continue
					}
					x.pl.Position = last + 1
				}
				last = x.pl.Position
			}
		}
	}
	if len(p.Rows) > 0 {
		var pinned, automatic []Row
		for _, row := range p.Rows {
			if row.Placement.Mode == PlacementPinned && row.Placement.Position > 0 {
				pinned = append(pinned, row)
			} else {
				automatic = append(automatic, row)
			}
		}
		slices.SortStableFunc(pinned, func(a, b Row) int {
			return a.Placement.Position - b.Placement.Position
		})
		next := 0
		for i, row := range pinned {
			// Leave enough slots for the remaining pins, including late
			// anchors on old pages whose list is shorter than their positions.
			slot := min(max(row.Placement.Position-1, next), len(p.Rows)-len(pinned)+i)
			filled := copy(p.Rows[next:slot], automatic)
			automatic = automatic[filled:]
			row.Placement.Position = slot + 1
			p.Rows[slot] = row
			next = slot + 1
		}
		copy(p.Rows[next:], automatic)
	}
	order := map[string]int{}
	for i, r := range p.Rows {
		order[r.ID] = i
	}
	for v := range p.Variants {
		var own []pin
		for j := range p.Variants[v].Rows {
			override := &p.Variants[v].Rows[j]
			if override.Placement == nil {
				continue
			}
			if bannerIDs[override.Row] {
				place := bannerPlacement(*override.Placement)
				override.Placement = &place
			} else if pl := override.Placement; pl.Mode == PlacementPinned && pl.Position > 0 {
				own = append(own, pin{pl, order[override.Row]})
			}
		}
		settle(own)
	}
	if len(banners) > 0 {
		p.Rows = append(banners, p.Rows...)
	}
}

const RowSourceFeaturedBanner = "featured-banner"

const (
	BannerVisibleRows = "visible-rows"
	BannerFirstRow    = "first-row"
)

func bannerPlacement(place RowPlacement) RowPlacement {
	if place.Mode == PlacementPinned {
		place.Mode = PlacementAuto
	}
	place.Position, place.NotAbove, place.NotBelow = 0, 0, 0
	return place
}

// RowPlacementHub names the same automatic shelf across protocol producers.
func RowPlacementHub(id string) string {
	for _, prefix := range []string{"movie.recentlyadded.", "tv.recentlyadded.", "vela.hero.recently-added."} {
		if library, ok := strings.CutPrefix(id, prefix); ok {
			if n, err := strconv.ParseInt(library, 10, 64); err == nil && n > 0 && strconv.FormatInt(n, 10) == library {
				return "library.recent." + library
			}
		}
	}
	return id
}

// FillRowLibraryName fills an owner's row name for one library: "{library}"
// becomes the library's name. A row over several libraries (or none) drops
// the placeholder and the space before it, as the designer shows it.
func FillRowLibraryName(name, library string) string {
	if library == "" {
		name = strings.ReplaceAll(name, " {library}", "")
	}
	return strings.TrimSpace(strings.ReplaceAll(name, "{library}", library))
}
