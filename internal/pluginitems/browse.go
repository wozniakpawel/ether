package pluginitems

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// BrowseQuery specifies a keyset-paged browse over a plugin library and level
// (spec §2.3, §3.4).
type BrowseQuery struct {
	// NoTotal avoids count queries for clients using cursor continuation.
	NoTotal bool
	// CheapTotal, when combined with NoTotal, still populates Total (and sets
	// BrowsePage.TotalExact) when the exact count is available cheaply from
	// plugin_item_tally or a single-parent child count, without scanning the
	// whole library.
	CheapTotal               bool
	OrderedLibrary           bool
	ProjectedVisibility      string
	ProjectedVisibilityArgs  []any
	projectedCount           string // ProjectedVisibility for a total, with the same arguments
	ProjectedReleaseOldest   time.Time
	ProjectedReleaseUpcoming time.Time
	TitleFilter              *core.Filter
	ShelfPolicy              *TitleRankPolicy
	ViewerHistoryOnly        bool
	Policy                   *libraryfilter.Filter
	TabPolicy                *libraryfilter.Filter
	ViewerID                 int64
	Hidden                   bool
	LibraryID                core.LibraryID
	CollectionID             int64
	MemberRefs               []core.ItemRef // nil reads the library; a non-nil slice supplies the complete scope
	ScopePolicy              *libraryfilter.Filter
	ParentRef                core.ItemRef
	Level                    string
	Levels                   []string
	AnyLevel                 bool
	PersonID                 int64
	Sort                     string              // title (default), added, released, year, rating, index, lastViewed
	Desc                     bool                // false = default direction for Sort; true = reverse
	Facets                   map[string][]string // field key -> values, any of (OR within key, AND across keys)
	// AllFacets requires every listed value per field; ExcludeFacets
	// drops items having any listed value; AnyGroups adds one OR-group
	// per entry (a single {field, values} list or {any: [...]} across
	// fields, #767, #807); Empty tests field presence/absence per key;
	// ExcludeQuery drops items matching the same text search as Search.
	AllFacets     map[string][]string
	ExcludeFacets map[string][]string
	AnyGroups     []core.KindBrowseFacetGroup
	Empty         map[string]bool
	ExcludeQuery  string
	// Watched filters on the viewer's watch state in SQL (ViewerID):
	// true keeps items with a state_watch view_count > 0, false keeps
	// items without one. Nil applies no watched predicate.
	Watched *bool
	// MaxContentRating caps items at this content-rating enforcement
	// level in SQL (persisted rating_level). Unrated items never pass a
	// cap, matching contentrating.EnforceExceeds. Empty is uncapped.
	MaxContentRating string
	// ExcludeKeys drops these members by RatingKey. Excluding a source item
	// does not exclude its separately picked parts. Callers bound
	// the list; non-plugin keys are ignored.
	ExcludeKeys []core.RatingKey
	// ReleaseFrom filters known release dates by an inclusive Unix timestamp.
	ReleaseFrom *int64
	Cursor      string // opaque keyset cursor
	Offset      int
	Limit       int
	seek        bool           // keep the ordered item scan for an offset boundary
	shelfRefs   []core.ItemRef // bounded last-complete candidates, checked by the full current predicate
}

// BrowsePage is a keyset page of plugin items.
type BrowsePage struct {
	Items            []core.KindItem `json:"items"`
	Total            int             `json:"total"`
	TotalExact       bool            `json:"-"`
	NextCursor       string          `json:"nextCursor,omitempty"`
	Retained         bool            `json:"-"`
	admissionPending bool
}

// FacetCount is a single facet value and item count.
type FacetCount struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

// FacetBucket is one discrete facet bucket (id, label, count) for browse UIs.
type FacetBucket struct {
	ID              string `json:"id"`
	Label           string `json:"label"`
	Count           int    `json:"count"`
	CountLowerBound bool   `json:"countLowerBound,omitempty"`
}

type browseCursor struct {
	Sort       string  `json:"s"`
	Desc       bool    `json:"d,omitempty"`
	Phase      int     `json:"p,omitempty"`
	StartPhase bool    `json:"sp,omitempty"`
	StrVal     string  `json:"sv,omitempty"`
	IntVal     int64   `json:"iv,omitempty"`
	FloatVal   float64 `json:"fv,omitempty"`
	ItemRef    string  `json:"r"`
}

func encodeBrowseCursor(c browseCursor) string {
	b, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeBrowseCursor(raw string) (browseCursor, error) {
	var c browseCursor
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return c, fmt.Errorf("pluginitems: invalid cursor: %w", err)
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("pluginitems: invalid cursor payload: %w", err)
	}
	if c.ItemRef == "" && !c.StartPhase {
		return c, fmt.Errorf("pluginitems: cursor missing item_ref")
	}
	return c, nil
}

var errInvalidPageCursor = errors.New("Invalid page cursor")

func (c browseCursor) matchesSort(col string, desc, phased bool) bool {
	if c.Sort != col || c.Desc != desc {
		return false
	}
	if phased {
		return c.Phase >= 0 && c.Phase <= 1 && (!c.StartPhase || c.Phase == 1)
	}
	return c.Phase == 0 && !c.StartPhase
}

// normalizeSortField returns the canonical column name, value kind ("str", "int", "float", "last_viewed"),
// and default descending flag for a browse sort name.
func normalizeSortField(sortName string) (col string, kind string, defaultDesc bool) {
	switch strings.ToLower(strings.TrimSpace(sortName)) {
	case "", "title", "sort_title":
		return "sort_title", "str", false
	case "key":
		return "seq", "int", false
	case "updated", "updated_at":
		return "updated_at", "int", true
	case "added", "added_at", "date_added":
		return "added_at", "int", true
	case "released", "originally_available_at", "release_date":
		return "released", "int", true
	case "year":
		return "year", "int", true
	case "rating":
		return "rating", "float", true
	case "track_order":
		return "track_order", "str", false
	case "index", "idx":
		return "idx", "int", false
	case "lastviewed", "last_viewed", "played":
		return "last_viewed_at", "last_viewed", true
	default:
		return "sort_title", "str", false
	}
}

func parseBrowseSort(q BrowseQuery) (col, kind string, desc, defaultDesc bool) {
	if key, direction, ok := plugins.ParseKindFieldSort(q.Sort); ok {
		return "field:" + key, "field", direction == "desc" || (direction == "" && q.Desc), false
	}
	name := strings.ToLower(strings.TrimSpace(q.Sort))
	hasAsc, hasDesc := strings.HasSuffix(name, ":asc"), strings.HasSuffix(name, ":desc")
	if hasAsc || hasDesc {
		name = name[:strings.LastIndexByte(name, ':')]
	}
	col, kind, defaultDesc = normalizeSortField(name)
	if col == "seq" && q.CollectionID > 0 {
		col = "rating_key"
	}
	desc = defaultDesc != q.Desc
	if hasAsc || hasDesc {
		desc = hasDesc
	}
	return col, kind, desc, defaultDesc
}

// browseDriver describes a positive plugin_item_fields subquery that drives a
// Browse query (both the page statement and its paired COUNT(*)) from the most
// selective positive facet, with every remaining facet / exclusion probed via
// correlated EXISTS / NOT EXISTS on (item_ref, field, ...).
type browseDriver struct {
	cteSQL     string
	cteArgs    []any
	existsSQL  string // correlated EXISTS predicate on alias `i`, for last_viewed Phase 0 and legacy callers
	existsArgs []any
	estCount   int
	memberRefs bool
	textField  string
	textValues []string
}

type browseQueryPlan struct {
	driver           *browseDriver
	collectionDriver *browseDriver
	admissionPending bool
	shelfAdmission   shelfAdmissionRead
	shelfDigital     *shelfDigitalRelease
	collectionID     int64
	ratingCap        int
	scoreFloor       int
	libraryID        core.LibraryID
	matchSort        string
	keyIndex         string
	projectedCount   bool
	countWhere       string
	baseWhere        string
	baseArgs         []any
	viewerID         int64
	empty            bool
}

func (p browseQueryPlan) pageSQLAndArgs(isPG bool, cols, pageWhere string, pageArgs []any, orderBy string, limitPlusOne int, offsets ...int) (string, []any) {
	if p.shelfAdmission.served && len(offsets) == 0 {
		if query, args, ok := p.shelfPage(isPG, cols, pageWhere, pageArgs, orderBy, limitPlusOne); ok {
			return query, args
		}
	}
	if p.collectionID > 0 {
		if strings.HasPrefix(orderBy, "i.updated_at ") || strings.HasPrefix(orderBy, "i.rating_key ") {
			where, args := collectionPredicate(p.collectionID, p.libraryID)
			from := collectionIndexSource(isPG, orderBy)
			return "SELECT " + collectionProjectedCols(cols) + " FROM " + from +
					" WHERE " + where + " AND " + pageWhere + " ORDER BY " +
					strings.ReplaceAll(orderBy, "i.", "r.") + " LIMIT ? OFFSET ?",
				append(append(args, pageArgs...), limitPlusOne, browseOffset(offsets))
		}
		from := collectionIndexSource(isPG, orderBy)
		fixedTieOrder := strings.HasPrefix(orderBy, "i.released ")
		where, args := collectionPredicate(p.collectionID, p.libraryID)
		if p.collectionDriver != nil {
			offset := 0
			if len(offsets) > 0 {
				offset = offsets[0]
			}
			from = collectionFacetEntries(isPG, p.collectionDriver.cteSQL)
			order := strings.ReplaceAll(orderBy, "i.", "r.")
			if !fixedTieOrder && strings.Contains(order, " DESC,") {
				order = strings.Replace(order, "r.item_ref ASC", "r.item_ref DESC", 1)
			}
			if strings.HasPrefix(cols, "i.") {
				cols = collectionProjectedCols(cols)
			}
			scopeArgs := append(append([]any(nil), p.collectionDriver.cteArgs...), p.collectionID)
			scopeArgs = append(scopeArgs, args...)
			scopeArgs = append(scopeArgs, pageArgs...)
			return "SELECT " + cols + " FROM " + from + " WHERE " + where + " AND " + pageWhere + " ORDER BY " + order + " LIMIT ? OFFSET ?",
				append(scopeArgs, limitPlusOne, offset)
		}
		// Move the keyset to the same index that supplies the ordering.
		baseLen := len(p.baseWhere)
		keyset := pageWhere[baseLen:]
		order := strings.ReplaceAll(orderBy, "i.", "r.")
		if !fixedTieOrder && strings.Contains(order, ",") && strings.Contains(order, " DESC,") {
			order = strings.Replace(order, "r.item_ref ASC", "r.item_ref DESC", 1)
		}
		offset := 0
		if len(offsets) > 0 {
			offset = offsets[0]
		}
		if (p.ratingCap > 0 || (p.scoreFloor > 0 && p.scoreFloor <= 10)) && strings.Contains(orderBy, ",") {
			field := strings.TrimPrefix(strings.Fields(orderBy)[0], "i.")
			bandColumn, index, first, last := "rating_level", "plugin_collection_rating_"+field, 1, p.ratingCap
			if p.scoreFloor > 0 && p.scoreFloor <= 10 {
				bandColumn, index, first, last = "score_band", "plugin_collection_score_"+field, p.scoreFloor, 10
			}
			if field == "track_order" {
				index += "_asc"
			} else if fixedTieOrder && strings.Contains(order, " DESC,") {
				index += "_desc"
			}
			driver := "plugin_collection_items r"
			if !isPG {
				driver += " INDEXED BY " + index
			}
			ranked := collectionEntryJoin(isPG, driver)
			var arms []string
			var mergedArgs []any
			for band := first; band <= last; band++ {
				arms = append(arms, "SELECT * FROM (SELECT r.item_ref,r."+field+" AS order_value FROM "+ranked+
					" WHERE "+where+" AND r."+bandColumn+"=? AND "+p.baseWhere+keyset+" ORDER BY "+order+" LIMIT ?) band")
				mergedArgs = append(mergedArgs, args...)
				mergedArgs = append(mergedArgs, band)
				mergedArgs = append(mergedArgs, pageArgs...)
				mergedArgs = append(mergedArgs, offset+limitPlusOne)
			}
			direction := "ASC"
			if strings.Contains(order, " DESC,") {
				direction = "DESC"
			}
			tieDirection := direction
			if fixedTieOrder {
				tieDirection = "ASC"
			}
			merged := "WITH keys AS (" + strings.Join(arms, " UNION ALL ") + "), chosen AS (SELECT * FROM keys ORDER BY order_value " + direction + ",item_ref " + tieDirection + " LIMIT ? OFFSET ?)"
			picked := collectionEntryJoin(isPG, "chosen k JOIN plugin_collection_items r ON r.collection_id=? AND r.item_ref=k.item_ref")
			return merged + " SELECT " + collectionProjectedCols(cols) + " FROM " + picked + " ORDER BY " + order,
				append(mergedArgs, limitPlusOne, offset, p.collectionID)
		}

		query := "SELECT " + collectionProjectedCols(cols) + " FROM " + from + " WHERE " + where + " AND " + p.baseWhere + keyset + " ORDER BY " + order + " LIMIT ?"
		params := append(append(args, pageArgs...), limitPlusOne)
		if offset > 0 {
			query += " OFFSET ?"
			params = append(params, offset)
		}
		return query, params
	}
	if p.driver == nil {
		args := make([]any, 0, len(pageArgs)+1)
		args = append(args, pageArgs...)
		args = append(args, limitPlusOne)
		if p.matchSort != "" && len(offsets) == 0 {
			return p.matchFirstPageSQL("WITH ", cols, pageWhere, orderBy), args
		}
		if isPG && p.keyIndex == libraryTitleAscendingIndex {
			pageWhere += " AND " + libraryTitleAscendingPredicate
		}
		query := `SELECT ` + cols + `
FROM ` + p.itemOrderSource(isPG) + `
WHERE ` + pageWhere + `
ORDER BY ` + orderBy + `
LIMIT ?`
		if len(offsets) > 0 {
			query += " OFFSET ?"
			args = append(args, offsets[0])
		}
		return query, args
	}
	if isPG && p.driver.textField != "" && len(offsets) == 0 {
		return p.postgresTextFacetPage(cols, pageWhere, pageArgs, orderBy, limitPlusOne)
	}
	args := make([]any, 0, len(p.driver.cteArgs)+len(pageArgs)+1)
	args = append(args, p.driver.cteArgs...)
	args = append(args, pageArgs...)
	args = append(args, limitPlusOne)
	offsetSQL := ""
	if len(offsets) > 0 {
		offsetSQL = " OFFSET ?"
		args = append(args, offsets[0])
	}
	if isPG {
		// Materializing the narrow driver CTE and joining through a LIMIT 1
		// LATERAL probe fences PostgreSQL against planner cardinality skew
		// (e.g. walking the sort index or hash-joining broad facets).
		return `WITH _drv AS MATERIALIZED (
	` + p.driver.cteSQL + `
)
SELECT ` + cols + `
FROM _drv _d
CROSS JOIN LATERAL (
	SELECT ` + cols + `
	FROM plugin_items i
	WHERE i.item_ref = _d.item_ref AND ` + pageWhere + `
	LIMIT 1
) i
ORDER BY ` + orderBy + `
LIMIT ?` + offsetSQL, args
	}
	return `SELECT ` + cols + `
FROM (` + p.driver.cteSQL + `) _d
CROSS JOIN ` + p.sqliteItemSource() + `
WHERE i.item_ref = _d.item_ref AND ` + pageWhere + `
ORDER BY ` + orderBy + `
LIMIT ?` + offsetSQL, args
}

func (p browseQueryPlan) itemOrderSource(isPG bool) string {
	if !isPG && p.keyIndex != "" {
		return "plugin_items i INDEXED BY " + p.keyIndex
	}
	return "plugin_items i"
}

// Fence the filters from ORDER BY/LIMIT so PostgreSQL can plan a hash
// (anti-)join independently of the requested order. Keep only refs and the
// sort key in the materialized result, then read the payload for the page.
func (p browseQueryPlan) matchFirstPageSQL(prefix, cols, where, orderBy string) string {
	return prefix + `_matches AS MATERIALIZED (
	SELECT i.item_ref, i.` + p.matchSort + `
	FROM plugin_items i WHERE ` + where + `
), _page AS MATERIALIZED (
	SELECT i.item_ref FROM _matches i ORDER BY ` + orderBy + ` LIMIT ?
)
SELECT ` + cols + `
FROM _page p CROSS JOIN plugin_items i WHERE i.item_ref = p.item_ref
ORDER BY ` + orderBy
}

func (p browseQueryPlan) countSQLAndArgs(isPG bool) (string, []any) {
	return p.countQuery(isPG, false)
}

func (p browseQueryPlan) countQuery(isPG, bounded bool) (string, []any) {
	prefix, suffix := "SELECT COUNT(*)", ""
	if bounded {
		prefix, suffix = "SELECT COUNT(*) FROM (SELECT 1", " LIMIT ?) matches"
	}
	withLimit := func(args []any) []any {
		if !bounded {
			return args
		}
		return append(args[:len(args):len(args)], core.ItemTotalMatchLimit)
	}
	if p.collectionID > 0 {
		where, args := collectionPredicate(p.collectionID, p.libraryID)
		return prefix + " FROM " + collectionIndexSource(isPG, "") + " WHERE " + where + " AND " + p.countWhere + suffix,
			withLimit(append(args, p.baseArgs...))
	}
	if p.driver == nil {
		source := "plugin_items i"
		if !isPG && p.projectedCount {
			source += " INDEXED BY plugin_items_projected_count"
		}
		return prefix + " FROM " + source + " WHERE " + p.countWhere + suffix, withLimit(p.baseArgs)
	}
	args := make([]any, 0, len(p.driver.cteArgs)+len(p.baseArgs))
	args = append(args, p.driver.cteArgs...)
	args = append(args, p.baseArgs...)
	if isPG {
		materialized := " MATERIALIZED"
		if bounded {
			materialized = ""
		}
		return `WITH _drv AS` + materialized + ` (
	` + p.driver.cteSQL + `
)
` + prefix + `
FROM _drv _d
CROSS JOIN LATERAL (
	SELECT 1
	FROM plugin_items i
	WHERE i.item_ref = _d.item_ref AND ` + p.countWhere + `
	LIMIT 1
) _m` + suffix, withLimit(args)
	}
	return `WITH _drv(item_ref) AS (
	` + p.driver.cteSQL + `
)
` + prefix + `
FROM _drv _d
CROSS JOIN ` + p.sqliteItemSource() + `
WHERE i.item_ref = _d.item_ref AND ` + p.countWhere + suffix, withLimit(args)
}

func (p browseQueryPlan) sqliteItemSource() string {
	if p.driver != nil && p.driver.memberRefs {
		return "plugin_items i INDEXED BY sqlite_autoindex_plugin_items_1"
	}
	return "plugin_items i"
}

func (p browseQueryPlan) fullWhereAndArgs() (string, []any) {
	if p.collectionID > 0 {
		return p.baseWhere + " AND EXISTS (SELECT 1 FROM plugin_collection_items r WHERE r.collection_id=? AND r.item_ref=i.item_ref AND r.live=1)",
			append(append([]any(nil), p.baseArgs...), p.collectionID)
	}
	if p.driver == nil || p.driver.existsSQL == "" {
		return p.baseWhere, p.baseArgs
	}
	args := make([]any, 0, len(p.baseArgs)+len(p.driver.existsArgs))
	args = append(args, p.baseArgs...)
	args = append(args, p.driver.existsArgs...)
	return p.baseWhere + p.driver.existsSQL, args
}

func (s *Service) buildBrowsePredicates(
	ctx context.Context,
	q BrowseQuery,
	parentRef, level, col, kind string,
	desc, defaultDesc bool,
	limit int,
	tally browseTallyInfo,
) (baseWhere string, baseArgs []any, viewerID int64, empty bool, err error) {
	plan, err := s.buildBrowsePlan(ctx, q, parentRef, level, col, kind, desc, defaultDesc, limit, tally)
	if err != nil || plan.empty {
		return "", nil, plan.viewerID, plan.empty, err
	}
	w, a := plan.fullWhereAndArgs()
	return w, a, plan.viewerID, false, nil
}

func (s *Service) buildBrowsePlan(
	ctx context.Context,
	q BrowseQuery,
	parentRef, level, col, kind string,
	desc, defaultDesc bool,
	limit int,
	tally browseTallyInfo,
) (browseQueryPlan, error) {
	var shelfDigital *shelfDigitalRelease
	if q.ShelfPolicy != nil && q.ShelfPolicy.Viewer.DigitalOnly && len(q.ShelfPolicy.LevelTypes) == 1 &&
		len(q.ShelfPolicy.LevelTypes[core.TypeMovie]) != 0 {
		viewer := q.ShelfPolicy.Viewer
		shelfDigital = &shelfDigitalRelease{viewer.ReleaseCutoff, viewer.Now, viewer.AllowUpcoming}
	}
	driveFacetFromSort := q.ShelfPolicy == nil && shouldDriveFacetFromSortIndex(tally, col, kind, desc, defaultDesc, level, q.Levels, q.AnyLevel, limit)

	viewerID := q.ViewerID
	if viewerID <= 0 {
		viewerID = core.CatalogViewerID(ctx)
	}

	// A shelf page asks the shelf index once whether it serves the page.
	// The facet read below depends on the answer, so it may ask first.
	var (
		rank            TitleRankPolicy
		admission       shelfAdmissionRead
		admissionLoaded bool
	)
	if q.ShelfPolicy != nil {
		rank = *q.ShelfPolicy
		rank.ViewerID = viewerID
		rank.TitleGenresIndexed, rank.GenresUnknown = s.titleGenresIndexed(ctx), s.genresUnknownIn(ctx, rank.Decl.Key)
		rank.LibraryPolicy = q.Policy
		rank.ScopePolicy, rank.CollectionID = q.ScopePolicy, q.CollectionID
		rank.ProbeGenreByItem = true
	}
	loadAdmission := func() error {
		if admissionLoaded || q.ShelfPolicy == nil {
			return nil
		}
		admissionLoaded = true
		if !q.NoTotal || kind == "last_viewed" || kind == "field" || !slices.Contains(shelfRatingSorts, col) {
			return nil
		}
		var err error
		admission, err = s.shelfAdmissionForBrowse(ctx, q, rank, level, col, desc)
		return err
	}

	if core.HomePageWorkObserved(ctx) && q.ShelfPolicy != nil && q.NoTotal && !q.CheapTotal && !q.Hidden &&
		!q.ViewerHistoryOnly && kind != "last_viewed" && q.Cursor == "" && q.Offset == 0 &&
		q.shelfRefs == nil && q.MemberRefs == nil && q.ParentRef == "" {
		if err := loadAdmission(); err != nil {
			return browseQueryPlan{}, err
		}
		if !admission.served {
			ready, err := s.catalogueApplied(ctx, "pluginitems", hiddenIndexVersion)
			if err != nil {
				return browseQueryPlan{}, err
			}
			if !ready {
				// Home can still reuse saved candidates. A broad exact walk
				// can wait for the upgrade step that will wake Home.
				core.ReportHomeWorkPending(ctx)
				return browseQueryPlan{empty: true, admissionPending: true, viewerID: viewerID}, nil
			}
		}
	}

	var (
		filterWhere       strings.Builder
		filterArgs        []any
		driver            *browseDriver
		collectionDriver  *browseDriver
		driveFromFields   bool
		collectionClauses []browseFacetClause
	)

	if err := s.appendBrowseEmptyPlan(ctx, q.LibraryID, &filterWhere, &filterArgs, q.Empty, tally.emptyMatchFirst); err != nil {
		return browseQueryPlan{}, err
	}

	isPG := store.DialectOf(s.db) == store.Postgres
	if driveFacetFromSort {
		// Probe the covering PK (item_ref, field, v_text, v_int) (or
		// plugin_item_fields_pkey_idx on PostgreSQL) via correlated EXISTS so
		// SQLite/PostgreSQL walks the sort index and stops after limit+1
		// matches instead of sorting all matching rows (#682).
		appendCorrelatedTextClause(&filterWhere, &filterArgs, tally.positiveTextField, tally.positiveTextValues, false, isPG)
	} else {
		hasAnyFacet := q.PersonID > 0 || hasActiveFacets(q.Facets) || hasActiveFacets(q.AllFacets) || hasActiveFacets(q.ExcludeFacets) || hasActiveAnyGroups(q.AnyGroups)
		if hasAnyFacet {
			if q.PersonID > 0 && !core.IsPluginPersonID(q.PersonID) {
				return browseQueryPlan{empty: true}, nil
			}
			rec, err := s.GetKindByLibrary(ctx, q.LibraryID)
			if err != nil {
				return browseQueryPlan{}, err
			}
			types := make(map[string]string, len(rec.Decl.Fields))
			for _, field := range rec.Decl.Fields {
				types[field.Key] = field.Type
			}
			var peopleFields []string
			if q.PersonID > 0 {
				peopleFields = declaredPeopleFields(rec.Decl)
			}

			clauses, impossible := collectBrowseFieldClauses(q, types, peopleFields)
			if impossible {
				return browseQueryPlan{empty: true}, nil
			}
			collectionClauses = clauses

			driverIdx := -1
			if q.ShelfPolicy != nil {
				blocked := q.ShelfPolicy.Viewer.BlockedGenres
				for _, clause := range clauses {
					if clause.kind != clauseText || clause.negate || !isTalliedTextType(types[clause.key]) {
						continue
					}
					if slices.Contains(titleGenreAliases, clause.key) && shelfGenresAllBlocked(clause.vals, blocked) {
						return browseQueryPlan{empty: true}, nil
					}
				}
			}
			if parentRef == "" {
				var tallyEmpty bool
				driverIdx, tallyEmpty = pickBrowseDriver(clauses, tally)
				if tallyEmpty {
					return browseQueryPlan{empty: true}, nil
				}
			}
			if driverIdx >= 0 && q.ShelfPolicy != nil {
				// A page the shelf index serves reads the index, whatever the
				// tally says. Its plan keeps the facet driver at every size, so
				// a fallback read of the same plan reads only the matches.
				if err := loadAdmission(); err != nil {
					return browseQueryPlan{}, err
				}
				if admission.building {
					core.ReportHomeWorkPending(ctx)
					return browseQueryPlan{empty: true, admissionPending: true, viewerID: viewerID}, nil
				}
				if admission.served && len(admission.cells) == 0 {
					return browseQueryPlan{empty: true, viewerID: viewerID}, nil
				}
				if !admission.served && shelfFacetWalksOrder(q, clauses, driverIdx, tally, parentRef, col, kind, desc, limit) {
					// The facet is checked by key on the ordered walk, like
					// the library's other filters.
					driverIdx = -1
					if shelfFacetWalkSeen != nil {
						shelfFacetWalkSeen()
					}
				}
			}
			if driverIdx >= 0 {
				dc := clauses[driverIdx]
				cteSQL, cteArgs := buildClauseDriverSQL(dc, isPG)
				var exBuf strings.Builder
				var exArgs []any
				appendClauseExistsSQL(&exBuf, &exArgs, dc, isPG)
				driver = &browseDriver{
					cteSQL:     cteSQL,
					cteArgs:    cteArgs,
					existsSQL:  exBuf.String(),
					existsArgs: exArgs,
					estCount:   dc.estCount,
				}
				if dc.kind == clauseText {
					driver.textField = dc.key
					driver.textValues = dc.vals
				}
				driveFromFields = true
			}
			for idx, c := range clauses {
				if idx == driverIdx {
					continue
				}
				appendBrowseClauseSQL(&filterWhere, &filterArgs, c, types, isPG)
			}
		}
		if !q.Hidden && (q.TabPolicy.HasPositiveViewerFilter() || q.Policy.HasPositiveViewerFilter()) {
			driveFromFields = true
		}
	}

	seqSQL, seqArgs := q.TabPolicy.PluginRatingCandidateSeqs(viewerID)
	if seqSQL == "" && !q.Hidden {
		seqSQL, seqArgs = q.Policy.PluginRatingCandidateSeqs(viewerID)
	}
	if seqSQL != "" && (q.MemberRefs != nil || q.shelfRefs != nil || q.CollectionID > 0) {
		// The complete policy predicate below evaluates each picked item.
	} else if seqSQL != "" && q.seek {
		if driver != nil {
			filterWhere.WriteString(driver.existsSQL)
			filterArgs = append(filterArgs, driver.existsArgs...)
			driver = nil
		}
		filterWhere.WriteString(" AND EXISTS (SELECT 1 FROM (" + seqSQL + ") AS candidates WHERE candidates.seq = i.seq LIMIT 1 OFFSET 0)")
		filterArgs = append(filterArgs, seqArgs...)
	} else if seqSQL != "" {
		if driver != nil {
			filterWhere.WriteString(driver.existsSQL)
			filterArgs = append(filterArgs, driver.existsArgs...)
		}
		// Probe the unique seq index once per viewer-state candidate.
		driver = &browseDriver{
			cteSQL:  "SELECT (SELECT p.item_ref FROM plugin_items p WHERE p.seq = candidates.seq) AS item_ref FROM (" + seqSQL + ") AS candidates",
			cteArgs: seqArgs,
		}
	}

	if refs := q.MemberRefs; refs != nil || q.shelfRefs != nil {
		if q.shelfRefs != nil {
			refs = q.shelfRefs
		}
		if len(refs) == 0 {
			return browseQueryPlan{empty: true}, nil
		}
		if driver != nil && driver.existsSQL != "" {
			filterWhere.WriteString(driver.existsSQL)
			filterArgs = append(filterArgs, driver.existsArgs...)
		}
		query, encoded := memberRefSource(isPG, refs)
		driver = &browseDriver{cteSQL: query, cteArgs: []any{encoded}, estCount: len(refs), memberRefs: true}
		if q.CollectionID > 0 && q.shelfRefs != nil {
			collectionDriver = driver
			driver = nil
		}
	}

	if driver != nil && (q.CollectionID > 0 || col == "seq" && !driver.memberRefs) {
		filterWhere.WriteString(driver.existsSQL)
		filterArgs = append(filterArgs, driver.existsArgs...)
		driver = nil
	}

	// Base filter predicate.
	var bw strings.Builder
	baseArgs := []any{int64(q.LibraryID)}
	if !isPG && col != "seq" && (q.MemberRefs != nil || q.shelfRefs != nil || driveFromFields && parentRef == "" && kind != "field" && !q.seek) {
		bw.WriteString(`i.library_id + 0 = ?`)
	} else {
		bw.WriteString(`i.library_id = ?`)
	}
	// When driving a non-sort_title sort from its (library_id, col, item_ref)
	// index on SQLite, keep equality predicates on level/parent_ref from pulling
	// the planner onto plugin_items_browse / plugin_items_level_sort + TEMP B-TREE.
	// On a single-level library where every item already belongs to the requested
	// level, omit the redundant level/parent_ref check so SQLite can scan the
	// sort index as a covering index until EXISTS matches.
	// Ordered library pages have a level-aware index for each supported sort.
	// Keep their scope identical so the exact count is reusable across sorts.
	omitSingleLevel := !q.OrderedLibrary && tally.singleLevel && parentRef == "" && col != "sort_title" && kind != "field"
	sqliteSortIndexHint := !q.OrderedLibrary && driveFacetFromSort && col != "sort_title" && !isPG
	if parentRef != "" {
		bw.WriteString(` AND i.parent_ref = ?`)
		baseArgs = append(baseArgs, parentRef)
		if len(q.Levels) > 0 {
			placeholders := make([]string, len(q.Levels))
			for idx, lv := range q.Levels {
				placeholders[idx] = "?"
				baseArgs = append(baseArgs, strings.TrimSpace(lv))
			}
			bw.WriteString(` AND i.level IN (` + strings.Join(placeholders, ",") + `)`)
		} else if level != "" {
			bw.WriteString(` AND i.level = ?`)
			baseArgs = append(baseArgs, level)
		}
	} else if !omitSingleLevel {
		if len(q.Levels) > 0 {
			placeholders := make([]string, len(q.Levels))
			for idx, lv := range q.Levels {
				placeholders[idx] = "?"
				baseArgs = append(baseArgs, strings.TrimSpace(lv))
			}
			if sqliteSortIndexHint {
				bw.WriteString(` AND +i.level IN (` + strings.Join(placeholders, ",") + `)`)
			} else {
				bw.WriteString(` AND i.level IN (` + strings.Join(placeholders, ",") + `)`)
			}
		} else if level != "" {
			if sqliteSortIndexHint {
				bw.WriteString(` AND +i.level = ?`)
			} else {
				bw.WriteString(` AND i.level = ?`)
			}
			baseArgs = append(baseArgs, level)
		} else if !q.AnyLevel && q.PersonID <= 0 {
			// Default to root items when neither Level nor ParentRef is specified.
			if sqliteSortIndexHint {
				bw.WriteString(` AND +i.parent_ref = ''`)
			} else {
				bw.WriteString(` AND i.parent_ref = ''`)
			}
		}
	}
	if filterWhere.Len() > 0 {
		bw.WriteString(filterWhere.String())
		baseArgs = append(baseArgs, filterArgs...)
	}
	if q.TitleFilter != nil {
		rec, err := s.GetKindByLibrary(ctx, q.LibraryID)
		if err != nil {
			return browseQueryPlan{}, err
		}
		predicate, args := pluginTitleRequestPredicate(store.DialectOf(s.db), q, rec.Decl, s.titleGenresIndexed(ctx))
		if predicate != "" {
			bw.WriteString(" AND (" + predicate + ")")
			baseArgs = append(baseArgs, args...)
		}
	}
	if q.ShelfPolicy != nil {
		duration := positiveRankField(isPG, q.ShelfPolicy.DurationFields(), true)
		popularity := positiveRankField(isPG, []string{"popularity", "fans", "listeners"}, false)
		if err := loadAdmission(); err != nil {
			return browseQueryPlan{}, err
		}
		if admission.building {
			core.ReportHomeWorkPending(ctx)
			return browseQueryPlan{empty: true, admissionPending: true, viewerID: viewerID}, nil
		}
		if admission.served && len(admission.cells) == 0 {
			return browseQueryPlan{empty: true, viewerID: viewerID}, nil
		}
		if !admission.served && !q.Hidden && q.NoTotal && q.CollectionID == 0 && q.MemberRefs == nil && q.shelfRefs == nil && kind != "last_viewed" && kind != "field" {
			for _, policy := range []*libraryfilter.Filter{q.TabPolicy, q.Policy} {
				sql, args := policy.PluginShelfViewerRefs(viewerID)
				if sql == "" {
					continue
				}
				if driver != nil {
					bw.WriteString(driver.existsSQL)
					baseArgs = append(baseArgs, driver.existsArgs...)
				}
				driver = &browseDriver{cteSQL: "SELECT DISTINCT item_ref FROM (" + sql + ") viewer_candidates", cteArgs: args}
				break
			}
		}
		// The viewer's complete predicate runs on every row, whether or not
		// the shelf index chooses the rows. The index is never the authority
		// on what a viewer may see.
		predicate, args := rank.predicate(store.DialectOf(s.db), memberKeySQL(q.CollectionID > 0), popularity, duration)
		bw.WriteString(" AND (" + predicate + ")")
		baseArgs = append(baseArgs, args...)
	}
	if q.ProjectedVisibility != "" {
		bw.WriteString(" AND (" + q.ProjectedVisibility + ")")
		baseArgs = append(baseArgs, q.ProjectedVisibilityArgs...)
	}
	if !q.ProjectedReleaseOldest.IsZero() {
		where, args, err := s.projectedReleasePredicate(ctx, q)
		if err != nil {
			return browseQueryPlan{}, err
		}
		bw.WriteString(" AND (" + where + ")")
		baseArgs = append(baseArgs, args...)
	}
	if q.ReleaseFrom != nil {
		bw.WriteString(` AND i.released > 0 AND i.released >= ?`)
		baseArgs = append(baseArgs, *q.ReleaseFrom)
	}
	if q.MaxContentRating != "" {
		if lvl := contentrating.EnforceLevelOf(q.MaxContentRating); lvl == contentrating.Unrated {
			bw.WriteString(` AND 0=1`)
		} else {
			if q.CollectionID > 0 && kind != "field" && kind != "last_viewed" {
				bw.WriteString(` AND r.rating_level > 0 AND r.rating_level <= ?`)
			} else {
				bw.WriteString(` AND i.rating_level > 0 AND i.rating_level <= ?`)
			}
			baseArgs = append(baseArgs, int(lvl))
		}
	}
	appendExcludedMemberKeys(&bw, &baseArgs, q.ExcludeKeys, q.CollectionID > 0)
	appendWatchedFilter(&bw, &baseArgs, q.Watched, viewerID, q.CollectionID > 0)
	appendBrowseExcludeQuery(&bw, &baseArgs, q.ExcludeQuery, isPG)
	if err := s.appendVisibilityForViewer(ctx, &bw, &baseArgs, q.LibraryID, q.Policy, q.Hidden, viewerID); err != nil {
		return browseQueryPlan{}, err
	}
	if err := s.appendVisibilityForViewer(ctx, &bw, &baseArgs, q.LibraryID, q.ScopePolicy, false, viewerID); err != nil {
		return browseQueryPlan{}, err
	}
	if err := s.appendVisibilityForViewer(ctx, &bw, &baseArgs, q.LibraryID, q.TabPolicy, false, viewerID); err != nil {
		return browseQueryPlan{}, err
	}
	if q.CollectionID > 0 && q.shelfRefs == nil && !admission.served && col != "rating_key" {
		required := q.ScopePolicy.PluginRequiredTextFacets()
		required = append(required, q.TabPolicy.PluginRequiredTextFacets()...)
		if !q.Hidden {
			required = append(required, q.Policy.PluginRequiredTextFacets()...)
		}
		for _, facet := range required {
			collectionClauses = append(collectionClauses, browseFacetClause{kind: clauseText, key: facet.Field, vals: facet.Values})
		}
		var err error
		collectionDriver, err = s.collectionFacetDriver(ctx, q, collectionClauses, limit)
		if err != nil {
			return browseQueryPlan{}, err
		}
	}
	var matchSort string
	if len(tally.emptyMatchFirst) > 0 && driver == nil && col != "seq" {
		matchSort = col
		if kind == "last_viewed" {
			matchSort = "sort_title"
		}
	}
	var keyIndex string
	if col == "seq" {
		keyIndex = "plugin_items_library_seq"
		switch {
		case parentRef != "" || !omitSingleLevel && len(q.Levels) == 0 && level == "" && !q.AnyLevel && q.PersonID <= 0:
			keyIndex = "plugin_items_parent_seq"
		case !omitSingleLevel && len(q.Levels) == 0 && level != "":
			keyIndex = "plugin_items_level_seq"
		}
	}
	if q.OrderedLibrary && parentRef == "" && q.CollectionID == 0 && driver == nil &&
		matchSort == "" && keyIndex == "" && (!driveFromFields || q.seek) {
		singleLevel := !omitSingleLevel && len(q.Levels) == 0 && level != ""
		if isPG && col == "sort_title" && !desc && len(q.Levels) == 1 {
			singleLevel = true
		}
		keyIndex = libraryBrowseIndex(col, desc, singleLevel)
		if !isPG {
			keyIndex = sqliteLibraryBrowseIndex(col, singleLevel)
		}
	}
	countWhere := bw.String()
	if q.projectedCount != "" {
		countWhere = strings.Replace(countWhere, q.ProjectedVisibility, q.projectedCount, 1)
	}
	return browseQueryPlan{
		collectionID: q.CollectionID, libraryID: q.LibraryID, ratingCap: int(contentrating.EnforceLevelOf(q.MaxContentRating)), scoreFloor: int(max(q.TabPolicy.PluginScoreFloor(), q.ScopePolicy.PluginScoreFloor(), q.Policy.PluginScoreFloor())),
		matchSort:        matchSort,
		keyIndex:         keyIndex,
		projectedCount:   (q.ProjectedVisibility != "" || !q.ProjectedReleaseOldest.IsZero()) && (!driveFromFields || q.seek),
		driver:           driver,
		collectionDriver: collectionDriver,
		shelfAdmission:   admission,
		shelfDigital:     shelfDigital,
		baseWhere:        bw.String(),
		countWhere:       countWhere,
		baseArgs:         baseArgs,
		viewerID:         viewerID,
	}, nil
}

// Browse returns a keyset-paged slice of items in a library (spec §2.3, §3.4).
// Unfiltered totals are read from plugin_item_tally in O(1); filtered or
// child-scoped totals execute an exact COUNT(*) with the same WHERE clauses,
// so a filtered total is never a capped count presented as the total.
func (s *Service) Browse(ctx context.Context, q BrowseQuery) (BrowsePage, error) {
	if s == nil || s.db == nil {
		return BrowsePage{}, fmt.Errorf("pluginitems: nil service")
	}
	if q.LibraryID <= 0 {
		return BrowsePage{}, fmt.Errorf("pluginitems: library_id is required")
	}
	ctx, done, err := s.beginCatalogueReadWithGenreReceipt(ctx, q.ShelfPolicy != nil)
	if err != nil {
		return BrowsePage{}, err
	}
	defer done()
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultBrowseLimit
	}
	if limit > MaxBrowseLimit {
		limit = MaxBrowseLimit
	}

	col, kind, desc, defaultDesc := parseBrowseSort(q)
	var fieldSort indexedBrowseSort
	if kind == "field" {
		var err error
		fieldSort, err = s.resolveIndexedBrowseSort(ctx, q.LibraryID, col)
		if err != nil {
			return BrowsePage{}, err
		}
	}

	level := strings.TrimSpace(q.Level)
	parentRef := strings.TrimSpace(string(q.ParentRef))
	if err := checkFacetValueBound(q.AnyGroups, q.Facets, q.AllFacets, q.ExcludeFacets); err != nil {
		return BrowsePage{}, err
	}
	var parsedCursor browseCursor
	hasCursor := strings.TrimSpace(q.Cursor) != ""
	if hasCursor {
		var err error
		parsedCursor, err = decodeBrowseCursor(q.Cursor)
		if err != nil {
			return BrowsePage{}, err
		}
		if !parsedCursor.matchesSort(col, desc, kind == "field" || kind == "last_viewed") {
			return BrowsePage{}, errInvalidPageCursor
		}
	}
	hasFacets := q.ShelfPolicy != nil || q.ProjectedVisibility != "" || q.TitleFilter != nil || hasActiveFacets(q.Facets) || hasActiveFacets(q.AllFacets) || hasActiveFacets(q.ExcludeFacets) || hasActiveAnyGroups(q.AnyGroups) || len(q.Empty) > 0 || hasActiveExcludeQuery(q.ExcludeQuery) || !q.Policy.Passive() || !q.TabPolicy.Passive() || q.Hidden || q.PersonID > 0 || len(q.Levels) > 0 || q.AnyLevel || q.Watched != nil || q.MaxContentRating != "" || len(q.ExcludeKeys) > 0 || q.ReleaseFrom != nil

	// Probe O(1) item/field tallies before building the page query so single
	// tallied facets answer totals without COUNT(*), empty buckets return
	// immediately, and large facets can drive from the sort index (#682).
	tally, err := s.browseTallyProbe(ctx, q, parentRef, level)
	if err != nil {
		return BrowsePage{}, err
	}
	if (tally.totalExact && tally.total == 0) || tally.knownEmpty {
		if q.NoTotal && !q.CheapTotal {
			return BrowsePage{Items: []core.KindItem{}, Total: 0, TotalExact: false}, nil
		}
		return BrowsePage{Items: []core.KindItem{}, Total: 0, TotalExact: true}, nil
	}
	if q.ReleaseFrom != nil {
		tally.totalExact = false
	}

	if kind == "field" {
		// Field-led pages probe the item predicates per candidate.
		tally.emptyMatchFirst = nil
	}
	plan, err := s.buildBrowsePlan(ctx, q, parentRef, level, col, kind, desc, defaultDesc, limit, tally)
	if err != nil {
		return BrowsePage{}, err
	}
	if plan.empty {
		if q.NoTotal && !q.CheapTotal {
			return BrowsePage{Items: []core.KindItem{}, admissionPending: plan.admissionPending}, nil
		}
		return BrowsePage{Items: []core.KindItem{}, Total: 0, TotalExact: true}, nil
	}

	if kind == "last_viewed" {
		return s.browseLastViewed(ctx, q, plan, hasFacets, parentRef, level, tally, desc, limit, q.Offset)
	}

	if kind == "field" {
		if q.Offset > 0 {
			skip := s.skipIndexedField
			if q.CollectionID > 0 {
				skip = s.skipCollectionField
			}
			next, skipped, _, err := skip(ctx, q, plan, fieldSort, parsedCursor, desc, q.Offset)
			if err != nil {
				return BrowsePage{}, err
			}
			if next == "" {
				return BrowsePage{Total: skipped, TotalExact: true}, nil
			}
			parsedCursor, err = decodeBrowseCursor(next)
			if err != nil {
				return BrowsePage{}, err
			}
		}
		return s.browseIndexedField(ctx, q, plan, tally, fieldSort, parsedCursor, hasFacets, parentRef, level, desc, limit)
	}

	var items []core.KindItem
	if col == "released" && q.Offset > 0 {
		items, err = s.browseReleasedOffset(ctx, plan, desc, limit+1, q.Offset)
	} else if q.Offset > 0 {
		querySQL, queryArgs := plan.pageSQLAndArgs(store.DialectOf(s.db) == store.Postgres, prefixedItemCols("i."), plan.baseWhere, plan.baseArgs, browseOrderBy(col, desc), limit+1, q.Offset)
		items, err = s.queryItems(ctx, querySQL, queryArgs, false)
	} else if col == "released" {
		items, err = s.browseReleased(ctx, plan, parsedCursor, desc, limit+1)
	} else if q.OrderedLibrary && q.CollectionID == 0 && (col == "added_at" || col == "sort_title") {
		items, err = s.browseRanges(ctx, plan, libraryBrowseRanges(plan, col, kind, parsedCursor, desc), browseOrderBy(col, desc), limit+1)
	} else {
		pageWhere := plan.baseWhere
		pageArgs := append([]any(nil), plan.baseArgs...)

		if hasCursor {
			where, args := q.browseKeyset(col, kind, desc, parsedCursor)
			pageWhere += where
			pageArgs = append(pageArgs, args...)
		}

		orderBy := browseOrderBy(col, desc)
		isPG := store.DialectOf(s.db) == store.Postgres
		querySQL, queryArgs := plan.pageSQLAndArgs(isPG, prefixedItemCols("i."), pageWhere, pageArgs, orderBy, limit+1)

		items, err = s.queryItems(ctx, querySQL, queryArgs, false)
	}
	if err != nil {
		return BrowsePage{}, err
	}

	var nextCursor string
	if len(items) > limit {
		last := items[limit-1]
		items = items[:limit]
		cur := newBrowseCursor(col, desc, memberCursorRef(last), browseSortValue{
			Str:   browseStringSortValue(col, last),
			Int:   browseIntSortValue(col, last),
			Float: last.Rating,
		})
		nextCursor = encodeBrowseCursor(cur)
	}

	if len(items) > 0 {
		if err := s.hydrateArtSlice(ctx, items); err != nil {
			return BrowsePage{}, err
		}
	}

	total, totalExact, err := s.resolveBrowseTotal(ctx, q, plan, hasFacets, parentRef, tally, !hasCursor && q.Offset == 0 && nextCursor == "", len(items))
	if err != nil {
		return BrowsePage{}, err
	}
	return BrowsePage{
		Items:      items,
		Total:      total,
		TotalExact: totalExact,
		NextCursor: nextCursor,
	}, nil
}

// browseSortValue carries the value of the sort column of one row; only the
// field the column's kind reads is used.
type browseSortValue struct {
	Str   string
	Int   int64
	Float float64
}

// ChildIndexCursor positions an interrupted recursive child walk after item.
func ChildIndexCursor(item core.KindItem, sort string) string {
	col, _, desc, _ := parseBrowseSort(BrowseQuery{Sort: sort})
	return encodeBrowseCursor(newBrowseCursor(col, desc, memberCursorRef(item), browseSortValue{
		Int: int64(item.Index), Str: browseStringSortValue(col, item),
	}))
}

func browseStringSortValue(col string, item core.KindItem) string {
	if col == "track_order" {
		return item.TrackOrder
	}
	return item.SortTitle
}

// browseIntSortValue returns the integer sort column col of an item.
func browseIntSortValue(col string, it core.KindItem) int64 {
	switch col {
	case "seq":
		return it.Key.PluginSeq()
	case "rating_key":
		return int64(it.Key)
	case "updated_at":
		return it.UpdatedAt
	case "added_at":
		return it.AddedAt
	case "released":
		return it.Released
	case "year":
		return int64(it.Year)
	case "idx":
		return int64(it.Index)
	}
	return 0
}

// newBrowseCursor builds the keyset cursor that follows the row with item_ref
// ref and sort value v. Browse and SkipBrowse both build cursors here so they
// cannot disagree.
func newBrowseCursor(col string, desc bool, ref string, v browseSortValue) browseCursor {
	cur := browseCursor{Sort: col, Desc: desc, ItemRef: ref}
	switch col {
	case "sort_title", "track_order":
		cur.StrVal = v.Str
	case "seq", "rating_key", "updated_at", "added_at", "released", "year", "idx", "position":
		cur.IntVal = v.Int
	case "rating":
		cur.FloatVal = v.Float
	}
	return cur
}

// browseKeysetWhere returns the keyset predicate (with a leading AND) that
// keeps the rows after cur in a browse sorted by col, and its arguments. kind
// is the value kind parseBrowseSort reports for col. The sort column leads in
// a range-friendly form (i.<col> >= ? AND (i.<col> > ? OR i.item_ref > ?), with
// <= and < for a descending sort) and item_ref breaks ties ascending. Browse
// and SkipBrowse both build their predicate here so they cannot disagree.
func browseKeysetWhere(col, kind string, desc bool, cur browseCursor) (string, []any) {
	var curVal any
	switch kind {
	case "str":
		curVal = cur.StrVal
	case "int":
		curVal = cur.IntVal
	case "float":
		curVal = cur.FloatVal
	}
	op := ">"
	if desc {
		op = "<"
	}
	if col == "seq" || col == "rating_key" {
		return " AND i." + col + " " + op + " ?", []any{curVal}
	}
	if col == "track_order" {
		return " AND (i.track_order, i.item_ref) " + op + " (?, ?)", []any{curVal, cur.ItemRef}
	}
	return fmt.Sprintf(` AND (i.%s %s= ? AND (i.%s %s ? OR i.item_ref > ?))`, col, op, col, op),
		[]any{curVal, curVal, cur.ItemRef}
}

// browseKeyset applies the cursor to the relation that owns the order.
func (q BrowseQuery) browseKeyset(col, kind string, desc bool, cursor browseCursor) (string, []any) {
	where, args := browseKeysetWhere(col, kind, desc, cursor)
	if q.CollectionID <= 0 {
		return where, args
	}
	if col == "track_order" || col == "rating_key" {
		return strings.ReplaceAll(where, "i.", "r."), args
	}
	if col == "updated_at" {
		op := ">"
		if desc {
			op = "<"
		}
		return " AND (r.updated_at " + op + "= ? AND (r.updated_at " + op + " ? OR r.item_ref > ?))", args
	}
	op := ">"
	if desc {
		op = "<"
	}
	return " AND (r." + col + ", r.item_ref) " + op + " (?, ?)", []any{args[0], args[2]}
}

// browseOrderBy is the ORDER BY of a keyset browse over col: the sort column
// in its direction, then item_ref ascending. Shared with browseKeysetWhere's
// callers so the scan order and the predicate cannot drift.
func browseOrderBy(col string, desc bool) string {
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	if col == "seq" || col == "rating_key" {
		return "i." + col + " " + dir
	}
	tie := "ASC"
	if col == "track_order" {
		tie = dir
	}
	return fmt.Sprintf("i.%s %s, i.item_ref %s", col, dir, tie)
}

// largeFacetMinMatches is the minimum tallied match count before Browse drives
// a single positive text facet from the sort index rather than fetching and
// sorting every matching item row (#682). Package var for unit tests.
var largeFacetMinMatches = 1000

type browseTextTallyKey struct {
	field string
	val   string
}

type browsePersonTallyKey struct {
	field string
	pid   int64
}

type browseTallyInfo struct {
	emptyMatchFirst    map[string]bool
	totalExact         bool
	total              int
	knownEmpty         bool
	lowerBound         int
	libTotal           int
	singleLevel        bool
	positiveTextField  string
	positiveTextValues []string

	// Positive facet cardinality maps populated when libTally.active &&
	// parentRef == "" (including multi-facet and filtered queries) so
	// buildBrowsePlan picks the narrowest positive facet as driver in O(1).
	talliesActive bool
	textCounts    map[browseTextTallyKey]int
	personCounts  map[browsePersonTallyKey]int
}

func isTalliedTextType(ftype string) bool {
	switch ftype {
	case "string", "enum", "bool", "strings":
		return true
	default:
		return false
	}
}

func isSingleValuedTextType(ftype string) bool {
	switch ftype {
	case "string", "enum", "bool":
		return true
	default:
		return false
	}
}

// shelfFacetWalkSeen, when a test sets it, is called for each page plan
// that checks its facet on the library's order walk.
var shelfFacetWalkSeen func()

// shelfFacetWalkProbeCost is what one item the order walk passes costs
// against one item the facet driver reads, the weight of #682's rule.
// Package var so a test can keep every page on the facet driver.
var shelfFacetWalkProbeCost int64 = 8

// shelfFacetWalksOrder decides how a shelf page reads a positive text facet
// when the shelf index does not serve the page: the policy is still being
// built, the library has items waiting to be indexed, or no posting list
// holds the facet.
//
// Reading every item with the value and sorting them costs the number of
// items with the value, which grows with the library. Walking the library's
// order index and checking the facet on each item by key stops at the page:
// it reads about (items / items with the value) x the page size, which stays
// the same when the library grows by the same mix. The exact tally picks the
// cheaper read, with the same rule the unrestricted browse uses for #682.
// Both reads apply the same predicate, so the page is the same either way.
//
// The rule has no floor on the number of items with the value. A floor keeps
// the facet driver on every value under it, so that read grows with the
// library until the value reaches the floor: a value on 900 of 1,000 items
// read all 900 to show 20. The rule alone already keeps a rare value, or a
// small library, on the facet driver, where the driver reads less.
//
// Only a page the order index serves on its own is walked: the first page or
// a cursor page of an ordered library listing, with no total to count. A
// count, an offset, or a page another driver leads keeps the facet driver.
func shelfFacetWalksOrder(q BrowseQuery, clauses []browseFacetClause, driverIdx int, tally browseTallyInfo, parentRef, col, kind string, desc bool, limit int) bool {
	if !q.OrderedLibrary || parentRef != "" || q.CollectionID > 0 || q.MemberRefs != nil || q.Hidden ||
		!q.NoTotal || q.CheapTotal || q.Offset > 0 || len(tally.emptyMatchFirst) > 0 ||
		kind == "field" || kind == "last_viewed" || libraryBrowseIndex(col, desc, true) == "" ||
		q.TabPolicy.HasPositiveViewerFilter() || q.Policy.HasPositiveViewerFilter() {
		return false
	}
	dc := clauses[driverIdx]
	if dc.kind != clauseText || dc.negate || dc.estCount < 0 || !tally.talliesActive {
		return false
	}
	// A second positive filter could leave few items that pass both. Keep
	// the narrowest driver then. An exclusion passes most items.
	for i, c := range clauses {
		if i != driverIdx && !c.negate {
			return false
		}
	}
	// An item can hold several of the values, so the largest single count is
	// the most the walk can rely on.
	matches := 0
	for _, v := range dc.vals {
		matches = max(matches, tally.textCounts[browseTextTallyKey{field: dc.key, val: v}])
	}
	items := int64(tally.libTotal)
	if matches <= 0 || items <= 0 {
		return false
	}
	return int64(matches)*int64(matches) >= items*int64(limit+1)*shelfFacetWalkProbeCost
}

func shouldDriveFacetFromSortIndex(tally browseTallyInfo, col, kind string, desc, defaultDesc bool, level string, levels []string, anyLevel bool, limit int) bool {
	if tally.positiveTextField == "" || kind == "last_viewed" || kind == "field" {
		return false
	}
	var m int64
	switch {
	case tally.totalExact:
		m = int64(tally.total)
	case tally.lowerBound > 0:
		m = int64(tally.lowerBound)
	default:
		return false
	}
	if desc != defaultDesc {
		return false
	}
	if col == "sort_title" && level == "" && (anyLevel || len(levels) > 0) {
		// plugin_items_browse covers parent_ref='' and plugin_items_level_sort
		// covers level=?; AnyLevel / multi-level sort_title lacks item_ref order.
		return false
	}
	if m < int64(largeFacetMinMatches) {
		return false
	}
	n := int64(tally.libTotal)
	if n <= 0 {
		return false
	}
	return m*m >= n*int64(limit+1)*8
}

func dedupCleanValues(vals []string) []string {
	var out []string
	var seen map[string]struct{}
	for _, raw := range vals {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if len(out) == 0 {
			out = append(out, v)
			continue
		}
		if len(out) == 1 {
			if out[0] == v {
				continue
			}
			out = append(out, v)
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{}, len(vals))
			for _, existing := range out {
				seen[existing] = struct{}{}
			}
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

type activeBrowseFacet struct {
	mode facetMode
	key  string
	vals []string
}

func collectActiveBrowseFacets(q BrowseQuery) (active []activeBrowseFacet, hasDisjunction bool) {
	collect := func(m map[string][]string, mode facetMode) {
		for _, k := range sortedFacetKeys(m) {
			vals := dedupCleanValues(m[k])
			if len(vals) == 0 {
				continue
			}
			active = append(active, activeBrowseFacet{mode: mode, key: k, vals: vals})
		}
	}
	collect(q.Facets, facetAny)
	collect(q.AllFacets, facetAll)
	collect(q.ExcludeFacets, facetNone)
	for _, g := range q.AnyGroups {
		alts := activeAnyGroupAlts(g)
		switch len(alts) {
		case 0:
		case 1:
			active = append(active, activeBrowseFacet{mode: facetAny, key: alts[0].Field, vals: dedupCleanValues(alts[0].Values)})
		default:
			hasDisjunction = true
		}
	}
	return active, hasDisjunction
}

func (s *Service) queryFieldTallyCounts(ctx context.Context, libraryID core.LibraryID, tallyLevels []string, fieldVals map[string][]string) (map[browseTextTallyKey]int, error) {
	if len(fieldVals) == 0 {
		return nil, nil
	}
	out := make(map[browseTextTallyKey]int)
	fields := make([]string, 0, len(fieldVals))
	for fk := range fieldVals {
		fields = append(fields, fk)
	}
	sort.Strings(fields)
	isPG := store.DialectOf(s.db) == store.Postgres
	for _, fk := range fields {
		vals := dedupCleanValues(fieldVals[fk])
		if len(vals) == 0 {
			continue
		}
		var sqlBuf strings.Builder
		args := make([]any, 0, 3+len(tallyLevels)+2*len(vals))
		if len(tallyLevels) == 1 {
			sqlBuf.WriteString(`SELECT v_text, cnt FROM plugin_item_field_tally WHERE library_id = ? AND level = ? AND field = ?`)
			args = append(args, int64(libraryID), tallyLevels[0], fk)
		} else {
			lvPh := make([]string, len(tallyLevels))
			args = append(args, int64(libraryID))
			for i, lv := range tallyLevels {
				lvPh[i] = "?"
				args = append(args, lv)
			}
			args = append(args, fk)
			sqlBuf.WriteString(`SELECT v_text, SUM(cnt) FROM plugin_item_field_tally WHERE library_id = ? AND level IN (` + strings.Join(lvPh, ",") + `) AND field = ?`)
		}
		if isPG {
			appendPGMD5In(&sqlBuf, &args, "v_text", vals)
		} else {
			vPh := make([]string, len(vals))
			for i, v := range vals {
				vPh[i] = "?"
				args = append(args, v)
			}
			sqlBuf.WriteString(` AND v_text IN (` + strings.Join(vPh, ",") + `)`)
		}
		if len(tallyLevels) > 1 {
			sqlBuf.WriteString(` GROUP BY v_text`)
		}
		rows, err := s.catalogueReader(ctx).QueryContext(ctx, sqlBuf.String(), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var v string
			var cnt int
			if err := rows.Scan(&v, &cnt); err != nil {
				rows.Close()
				return nil, err
			}
			out[browseTextTallyKey{field: fk, val: v}] = cnt
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

func (s *Service) queryPersonTallyCounts(ctx context.Context, libraryID core.LibraryID, tallyLevels []string, fieldPIDs map[string][]int64) (map[browsePersonTallyKey]int, error) {
	if len(fieldPIDs) == 0 {
		return nil, nil
	}
	if err := s.requirePersonTallies(ctx, libraryID); err != nil {
		return nil, err
	}
	out := make(map[browsePersonTallyKey]int)
	fields := make([]string, 0, len(fieldPIDs))
	for fk := range fieldPIDs {
		fields = append(fields, fk)
	}
	sort.Strings(fields)
	for _, fk := range fields {
		pids := fieldPIDs[fk]
		if len(pids) == 0 {
			continue
		}
		var sqlBuf strings.Builder
		args := make([]any, 0, 3+len(tallyLevels)+len(pids))
		if len(tallyLevels) == 1 {
			sqlBuf.WriteString(`SELECT v_int, cnt FROM plugin_item_person_tally WHERE library_id = ? AND level = ? AND field = ?`)
			args = append(args, int64(libraryID), tallyLevels[0], fk)
		} else {
			lvPh := make([]string, len(tallyLevels))
			args = append(args, int64(libraryID))
			for i, lv := range tallyLevels {
				lvPh[i] = "?"
				args = append(args, lv)
			}
			args = append(args, fk)
			sqlBuf.WriteString(`SELECT v_int, SUM(cnt) FROM plugin_item_person_tally WHERE library_id = ? AND level IN (` + strings.Join(lvPh, ",") + `) AND field = ?`)
		}
		pPh := make([]string, len(pids))
		for i, pid := range pids {
			pPh[i] = "?"
			args = append(args, pid)
		}
		sqlBuf.WriteString(` AND v_int IN (` + strings.Join(pPh, ",") + `)`)
		if len(tallyLevels) > 1 {
			sqlBuf.WriteString(` GROUP BY v_int`)
		}
		rows, err := s.catalogueReader(ctx).QueryContext(ctx, sqlBuf.String(), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pid int64
			var cnt int
			if err := rows.Scan(&pid, &cnt); err != nil {
				rows.Close()
				return nil, err
			}
			out[browsePersonTallyKey{field: fk, pid: pid}] = cnt
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

func (s *Service) browseTallyProbe(ctx context.Context, q BrowseQuery, parentRef, level string) (browseTallyInfo, error) {
	if q.TitleFilter != nil {
		return browseTallyInfo{}, nil
	}
	if q.CollectionID > 0 {
		return s.collectionBrowseTally(ctx, q, parentRef, level)
	}
	if q.MemberRefs != nil {
		return browseTallyInfo{}, nil
	}
	if len(q.Empty) > 0 {
		return s.probeBrowsePresence(ctx, q, parentRef, level)
	}
	if hasActiveExcludeQuery(q.ExcludeQuery) {
		return browseTallyInfo{}, nil
	}
	noExtraFilters := q.ShelfPolicy == nil && q.ProjectedVisibility == "" && q.ProjectedReleaseOldest.IsZero() && q.Policy.Passive() && q.TabPolicy.Passive() && !q.Hidden && q.PersonID <= 0 && q.Watched == nil && q.MaxContentRating == "" && len(q.ExcludeKeys) == 0
	if parentRef != "" {
		if !noExtraFilters || hasActiveFacets(q.Facets) || hasActiveFacets(q.AllFacets) || hasActiveFacets(q.ExcludeFacets) || hasActiveAnyGroups(q.AnyGroups) {
			return browseTallyInfo{}, nil
		}
		var pLevels []string
		switch {
		case len(q.Levels) > 0:
			pLevels = dedupCleanValues(q.Levels)
			if len(pLevels) == 0 {
				return browseTallyInfo{}, nil
			}
		case level != "":
			pLevels = []string{level}
		}
		var n int
		var err error
		if len(pLevels) == 0 {
			err = s.catalogueReader(ctx).QueryRowContext(ctx,
				`SELECT COALESCE(SUM(child_count), 0) FROM plugin_item_parent_tally WHERE library_id = ? AND parent_ref = ?`,
				int64(q.LibraryID), parentRef).Scan(&n)
		} else if len(pLevels) == 1 {
			err = s.catalogueReader(ctx).QueryRowContext(ctx,
				`SELECT COALESCE(child_count, 0) FROM plugin_item_parent_tally WHERE library_id = ? AND parent_ref = ? AND child_level = ?`,
				int64(q.LibraryID), parentRef, pLevels[0]).Scan(&n)
			if errors.Is(err, sql.ErrNoRows) {
				n, err = 0, nil
			}
		} else {
			placeholders := make([]string, len(pLevels))
			args := make([]any, 0, len(pLevels)+2)
			args = append(args, int64(q.LibraryID), parentRef)
			for i, lv := range pLevels {
				placeholders[i] = "?"
				args = append(args, lv)
			}
			err = s.catalogueReader(ctx).QueryRowContext(ctx,
				`SELECT COALESCE(SUM(child_count), 0) FROM plugin_item_parent_tally WHERE library_id = ? AND parent_ref = ? AND child_level IN (`+strings.Join(placeholders, ",")+`)`,
				args...).Scan(&n)
		}
		if err != nil {
			return browseTallyInfo{}, err
		}
		if n == 0 {
			// Guard against raw-SQL test fixtures that seeded plugin_items without parent tallies.
			var hasAny bool
			var probeErr error
			if len(pLevels) == 1 {
				probeErr = s.catalogueReader(ctx).QueryRowContext(ctx,
					`SELECT EXISTS(SELECT 1 FROM plugin_items WHERE library_id = ? AND parent_ref = ? AND level = ?)`,
					int64(q.LibraryID), parentRef, pLevels[0]).Scan(&hasAny)
			} else {
				// Start at this parent's first entry in plugin_items_parent_seq.
				probeErr = s.catalogueReader(ctx).QueryRowContext(ctx,
					`SELECT COALESCE((
						SELECT TRUE FROM plugin_items WHERE library_id = ? AND parent_ref = ? ORDER BY seq LIMIT 1
					), FALSE)`,
					int64(q.LibraryID), parentRef).Scan(&hasAny)
			}
			if probeErr != nil {
				return browseTallyInfo{}, probeErr
			}
			if hasAny {
				return browseTallyInfo{}, nil
			}
		}
		return browseTallyInfo{total: n, totalExact: true}, nil
	}

	var (
		levels        []string
		anyLevel      bool
		defaultedRoot bool
		kindRec       KindRecord
		hasKind       bool
	)
	switch {
	case len(q.Levels) > 0:
		levels = dedupCleanValues(q.Levels)
		if len(levels) == 0 {
			return browseTallyInfo{}, nil
		}
	case level != "":
		levels = []string{level}
	case q.AnyLevel || q.PersonID > 0:
		anyLevel = true
	default:
		rec, err := s.GetKindByLibrary(ctx, q.LibraryID)
		if err != nil || len(rec.Decl.Levels) == 0 {
			return browseTallyInfo{}, nil
		}
		kindRec = rec
		hasKind = true
		defaultedRoot = true
		levels = []string{rec.Decl.Levels[0].Key}
	}

	libTally, err := s.libraryTally(ctx, q.LibraryID)
	if err != nil {
		return browseTallyInfo{}, err
	}
	if !libTally.active {
		return browseTallyInfo{}, nil
	}
	libTotal := libTally.libTotal

	levelTotal := libTotal
	if !anyLevel {
		levelTotal = 0
		for _, lv := range levels {
			levelTotal += libTally.levelCounts[lv]
		}
	}
	singleLevel := libTotal > 0 && levelTotal == libTotal && (!defaultedRoot || len(kindRec.Decl.Levels) == 1)

	active, hasDisjunction := collectActiveBrowseFacets(q)
	noExtraFilters = noExtraFilters && !hasDisjunction
	if len(active) == 0 && q.PersonID <= 0 {
		if noExtraFilters {
			return browseTallyInfo{totalExact: true, total: levelTotal, libTotal: libTotal, singleLevel: singleLevel}, nil
		}
		return browseTallyInfo{libTotal: libTotal, singleLevel: singleLevel}, nil
	}

	if !hasKind {
		rec, err := s.GetKindByLibrary(ctx, q.LibraryID)
		if err != nil {
			return browseTallyInfo{libTotal: libTotal, singleLevel: singleLevel}, nil
		}
		kindRec = rec
	}
	fieldTypes := make(map[string]string, len(kindRec.Decl.Fields))
	for _, fd := range kindRec.Decl.Fields {
		fieldTypes[fd.Key] = fd.Type
	}

	tallyLevels := levels
	if anyLevel {
		tallyLevels = []string{""}
	}

	// Single-facet exact-total + #682 sort-index fast path when no extra
	// filters apply.
	if noExtraFilters && len(active) == 1 {
		f := active[0]
		if !envelopeFacet(f.key) && isTalliedTextType(fieldTypes[f.key]) {
			singleValued := isSingleValuedTextType(fieldTypes[f.key])
			if singleValued && f.mode == facetAll && len(f.vals) > 1 {
				return browseTallyInfo{totalExact: true, total: 0, knownEmpty: true, libTotal: libTotal, singleLevel: singleLevel}, nil
			}
			if singleValued || len(f.vals) == 1 || f.mode == facetAny {
				counts, err := s.queryFieldTallyCounts(ctx, q.LibraryID, tallyLevels, map[string][]string{f.key: f.vals})
				if err != nil {
					return browseTallyInfo{}, err
				}
				var sumCnt, maxCnt int
				for _, v := range f.vals {
					c := counts[browseTextTallyKey{field: f.key, val: v}]
					sumCnt += c
					if c > maxCnt {
						maxCnt = c
					}
				}
				multiOrMultiVal := !singleValued && len(f.vals) > 1 && f.mode == facetAny
				if multiOrMultiVal {
					if sumCnt == 0 {
						return browseTallyInfo{totalExact: true, total: 0, knownEmpty: true, libTotal: libTotal, singleLevel: singleLevel}, nil
					}
					return browseTallyInfo{
						lowerBound:         maxCnt,
						libTotal:           libTotal,
						singleLevel:        singleLevel,
						positiveTextField:  f.key,
						positiveTextValues: f.vals,
						talliesActive:      true,
						textCounts:         counts,
					}, nil
				}
				if f.mode == facetNone {
					return browseTallyInfo{
						totalExact:    true,
						total:         max(0, levelTotal-sumCnt),
						libTotal:      libTotal,
						singleLevel:   singleLevel,
						talliesActive: true,
						textCounts:    counts,
					}, nil
				}
				return browseTallyInfo{
					totalExact:         true,
					total:              sumCnt,
					knownEmpty:         sumCnt == 0,
					libTotal:           libTotal,
					singleLevel:        singleLevel,
					positiveTextField:  f.key,
					positiveTextValues: f.vals,
					talliesActive:      true,
					textCounts:         counts,
				}, nil
			}
		}
	}

	// Multi-facet, multi-value AllFacets, people, or extra-filtered queries:
	// fetch O(1) positive facet tallies so buildBrowsePlan chooses the
	// narrowest positive facet as the driver and probes the rest via EXISTS.
	textFields := map[string][]string{}
	peopleFields := map[string][]int64{}
	for _, a := range active {
		if a.mode == facetNone || envelopeFacet(a.key) {
			continue
		}
		ft := fieldTypes[a.key]
		if isSingleValuedTextType(ft) && a.mode == facetAll && len(a.vals) > 1 {
			return browseTallyInfo{knownEmpty: true, totalExact: true, total: 0, libTotal: libTotal, singleLevel: singleLevel}, nil
		}
		if isTalliedTextType(ft) {
			textFields[a.key] = append(textFields[a.key], a.vals...)
			continue
		}
		if ft == "people" {
			pids := parsePeopleFacetIDs(a.vals)
			if len(pids) == 0 {
				return browseTallyInfo{knownEmpty: true, totalExact: true, total: 0, libTotal: libTotal, singleLevel: singleLevel}, nil
			}
			peopleFields[a.key] = appendUniqueInt64s(peopleFields[a.key], pids)
		}
	}
	if q.PersonID > 0 {
		if !core.IsPluginPersonID(q.PersonID) {
			return browseTallyInfo{knownEmpty: true, totalExact: true, total: 0, libTotal: libTotal, singleLevel: singleLevel}, nil
		}
		pFields := declaredPeopleFields(kindRec.Decl)
		if len(pFields) == 0 {
			return browseTallyInfo{knownEmpty: true, totalExact: true, total: 0, libTotal: libTotal, singleLevel: singleLevel}, nil
		}
		for _, fk := range pFields {
			peopleFields[fk] = appendUniqueInt64s(peopleFields[fk], []int64{q.PersonID})
		}
	}

	textCounts, err := s.queryFieldTallyCounts(ctx, q.LibraryID, tallyLevels, textFields)
	if err != nil {
		return browseTallyInfo{}, err
	}
	personCounts, err := s.queryPersonTallyCounts(ctx, q.LibraryID, tallyLevels, peopleFields)
	if err != nil {
		return browseTallyInfo{}, err
	}

	// If any positive tallied text clause has zero items in this library/level,
	// the intersection is guaranteed empty without scanning plugin_items.
	for _, a := range active {
		if a.mode == facetNone || envelopeFacet(a.key) || !isTalliedTextType(fieldTypes[a.key]) {
			continue
		}
		if a.mode == facetAll {
			for _, v := range a.vals {
				if textCounts[browseTextTallyKey{field: a.key, val: v}] == 0 {
					return browseTallyInfo{knownEmpty: true, totalExact: true, total: 0, libTotal: libTotal, singleLevel: singleLevel}, nil
				}
			}
			continue
		}
		sumCnt := 0
		for _, v := range a.vals {
			sumCnt += textCounts[browseTextTallyKey{field: a.key, val: v}]
		}
		if sumCnt == 0 {
			return browseTallyInfo{knownEmpty: true, totalExact: true, total: 0, libTotal: libTotal, singleLevel: singleLevel}, nil
		}
	}

	return browseTallyInfo{
		libTotal:      libTotal,
		singleLevel:   singleLevel,
		talliesActive: true,
		textCounts:    textCounts,
		personCounts:  personCounts,
	}, nil
}

func (s *Service) resolveBrowseTotal(
	ctx context.Context,
	q BrowseQuery,
	plan browseQueryPlan,
	hasFacets bool,
	parentRef string,
	tally browseTallyInfo,
	singlePage bool,
	itemCount int,
) (int, bool, error) {
	if q.NoTotal && !q.CheapTotal {
		return itemCount, false, nil
	}
	if tally.totalExact {
		return tally.total, true, nil
	}
	if q.CollectionID > 0 && q.TitleFilter == nil && !core.ExactListingTotal(ctx) {
		col, _, _, _ := parseBrowseSort(q)
		if col != "rating_key" {
			return itemCount, false, nil
		}
	}
	if singlePage {
		return itemCount, true, nil
	}

	isPG := store.DialectOf(s.db) == store.Postgres
	if core.BoundedItemTotals(ctx) && !core.ExactListingTotal(ctx) {
		query, args := plan.countQuery(isPG, true)
		var total int
		err := store.ScanRead(ctx, s.catalogueReader(ctx), query, args, &total)
		if total == core.ItemTotalMatchLimit && core.FirstPageItemTotal(ctx) {
			total = max(total, tally.libTotal)
			return total, false, err
		}
		return total, total < core.ItemTotalMatchLimit, err
	}
	countSQL, countArgs := plan.countSQLAndArgs(isPG)

	// Filtered collection counts depend on the collection membership epoch
	// in addition to the source catalogue revision.
	cacheable := (q.CollectionID == 0 || q.TitleFilter == nil && !core.ExactListingTotal(ctx)) && q.MemberRefs == nil && q.Watched == nil && !strings.Contains(plan.baseWhere, "state_watch")
	if core.ExactListingTotal(ctx) && q.ProjectedVisibility != "" {
		cacheable = false
	}
	var (
		ckey   string
		gen    uint64
		minute int64
	)
	if cacheable {
		rev, err := s.catalogueRevision(ctx)
		if err != nil {
			return 0, false, err
		}
		gen = rev.data
		// The stored release bounds already partition digital counts. Keep
		// the legacy minute key for additional policies that can depend on time.
		if q.ProjectedReleaseOldest.IsZero() || !q.Policy.Passive() || !q.TabPolicy.Passive() || !q.ScopePolicy.Passive() {
			minute = s.countMinuteBucket()
		}
		ckey = browseCountCacheKey("browse", countSQL, countArgs)
		if cached, ok := s.countCacheGet(ckey, gen, minute); ok {
			return cached, true, nil
		}
	}

	if q.NoTotal && q.CheapTotal {
		// Allow an exact child count for a single parent; avoid scanning a full
		// filtered plugin library.
		if parentRef == "" || hasFacets {
			return itemCount, false, nil
		}
	}

	var total int
	if err := s.catalogueReader(ctx).QueryRowContext(ctx, countSQL, countArgs...).Scan(&total); err != nil {
		return 0, false, err
	}
	if cacheable {
		s.countCachePut(ckey, total, gen, minute)
	}
	return total, true, nil
}

const smallPluginLibraryMax = 5000

func (s *Service) libraryHasAtMostItems(ctx context.Context, itemWhere string, itemArgs []any, maxItems int) (bool, error) {
	qArgs := append(append([]any(nil), itemArgs...), maxItems+1)
	var n int
	if err := s.catalogueReader(ctx).QueryRowContext(ctx,
		`SELECT COUNT(*) FROM (SELECT 1 FROM plugin_items i WHERE `+itemWhere+` LIMIT ?) s`,
		qArgs...).Scan(&n); err != nil {
		return false, err
	}
	return n <= maxItems, nil
}

// FacetPage is one field's filter values in display order. Truncated means
// the field has more distinct values than the limit returned.
type FacetPage struct {
	Values    []FacetCount `json:"values"`
	Truncated bool         `json:"truncated,omitempty"`
}

// Facets lists a field's values. The query keeps the most common values when
// a field has more than limit; the page is then ordered for reading: an enum
// in its declared order, text values alphabetically, numbers by count.
func (s *Service) Facets(ctx context.Context, libraryID core.LibraryID, level, fieldKey string, limit int) (FacetPage, error) {
	if s == nil || s.db == nil {
		return FacetPage{}, fmt.Errorf("pluginitems: nil service")
	}
	fieldKey = strings.TrimSpace(fieldKey)
	if libraryID <= 0 || fieldKey == "" {
		return FacetPage{}, fmt.Errorf("pluginitems: library_id and field_key are required")
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	fetch := limit + 1

	var (
		query string
		args  []any
	)
	isRating := fieldKey == "rating"
	if envelopeFacet(fieldKey) {
		kind := fieldKey
		switch fieldKey {
		case "released":
			kind = "release-second"
		}
		level = strings.TrimSpace(level)
		if level == "" {
			kind = "all-" + kind
		}
		value := "CAST(bucket AS TEXT)"
		if isRating {
			value = "bucket"
		}
		query = "SELECT " + value + " AS value, cnt FROM plugin_facet_number_count WHERE " +
			numericTallyScope + " ORDER BY cnt DESC, bucket ASC LIMIT ?"
		args = []any{int64(libraryID), level, kind, "", fetch}
	} else {
		args = []any{int64(libraryID), strings.TrimSpace(level), fieldKey}
		var pickerValues []string
		if rec, err := s.GetKindByLibrary(ctx, libraryID); err == nil {
			for _, f := range rec.Decl.Fields {
				if f.Key == fieldKey {
					pickerValues = f.FacetValues
					break
				}
			}
		}
		query = `
			SELECT v_text, cnt
			FROM plugin_item_field_tally
			WHERE library_id = ? AND level = ? AND field = ? AND cnt > 0` + facetPickerPredicate("v_text", pickerValues, &args) + `
			ORDER BY cnt DESC, v_text ASC
			LIMIT ?`
		args = append(args, fetch)
	}

	rows, err := s.catalogueReader(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return FacetPage{}, err
	}
	defer rows.Close()

	var out []FacetCount
	for rows.Next() {
		var fc FacetCount
		if isRating {
			var key int64
			if err := rows.Scan(&key, &fc.Count); err != nil {
				return FacetPage{}, err
			}
			fc.Value = numericFacetLabel(facetKeyFloat(key))
		} else if err := rows.Scan(&fc.Value, &fc.Count); err != nil {
			return FacetPage{}, err
		}
		out = append(out, fc)
	}
	if err := rows.Err(); err != nil {
		return FacetPage{}, err
	}
	page := FacetPage{Values: out}
	if len(out) > limit {
		page.Values, page.Truncated = out[:limit], true
	}
	if !envelopeFacet(fieldKey) {
		if rec, err := s.GetKindByLibrary(ctx, libraryID); err == nil {
			for _, f := range rec.Decl.Fields {
				if f.Key == fieldKey {
					orderFacetValues(page.Values, f.Type, f.Enum)
					break
				}
			}
		}
	}
	return page, nil
}

// HasFacetValue looks up one exact text value in the field tally.
func (s *Service) HasFacetValue(ctx context.Context, libraryID core.LibraryID, level, field, value string) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM plugin_item_field_tally
		WHERE library_id=? AND level=? AND field=? AND v_text=? AND cnt>0)`
	if store.DialectOf(s.db) == store.Postgres {
		query = `SELECT EXISTS(SELECT 1 FROM plugin_item_field_tally
			WHERE library_id=? AND level=? AND field=? AND v_text=? AND md5(v_text)=md5(?) AND cnt>0)`
		var exists bool
		err := s.catalogueReader(ctx).QueryRowContext(ctx, query, libraryID, level, field, value, value).Scan(&exists)
		return exists, err
	}
	var exists bool
	err := s.catalogueReader(ctx).QueryRowContext(ctx, query, libraryID, level, field, value).Scan(&exists)
	return exists, err
}

// FacetBuckets returns discrete filter buckets for a declared or envelope facet
// field on libraryID, respecting library visibility policy:
//   - date (and envelope released): UTC years ("2024"), newest year first
//   - <date>-decade (and envelope decade): UTC decades ("1990" / "1990s"), newest first
//   - duration: discrete duration ranges ("Under 10 min", ...), omitting empty
//   - int (and envelope year): distinct values when <= 50, else clean ranges
//   - float (and envelope rating): distinct values when <= 50, else clean ranges
//   - enum: declared order
//   - string, strings, bool, people: alphabetical order
func (s *Service) FacetBuckets(ctx context.Context, libraryID core.LibraryID, level string, policy *libraryfilter.Filter, fieldKey string) ([]FacetBucket, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("pluginitems: nil service")
	}
	fieldKey = strings.TrimSpace(fieldKey)
	if libraryID <= 0 || fieldKey == "" {
		return nil, fmt.Errorf("pluginitems: library_id and field_key are required")
	}
	ctx, done, err := s.beginCatalogueRead(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rec, err := s.GetKindByLibrary(ctx, libraryID)
	if err != nil {
		return nil, err
	}

	targetLevel := effectiveRootLevel(rec, level)

	fieldsByKey := make(map[string]plugins.KindField, len(rec.Decl.Fields))
	for _, fd := range rec.Decl.Fields {
		fieldsByKey[fd.Key] = fd
	}

	base, _ := libraryfilter.SplitDateDecadeFacet(fieldKey)
	tally := numericTally(libraryID, targetLevel, fieldKey, fieldsByKey[fieldKey].Type, fieldsByKey[base].Type)
	if tally.kind != "" {
		if targetLevel == "" {
			return []FacetBucket{}, nil
		}
		return s.numericTallyBuckets(ctx, tally, policy)
	}

	itemWhere, fieldDrivenWhere, itemArgs, err := s.buildRootItemPredicates(ctx, rec, level, policy)
	if err != nil {
		return nil, err
	}
	var libTally libraryTallyState
	if policy.Passive() {
		libTally, err = s.libraryTally(ctx, libraryID)
		if err != nil {
			return nil, err
		}
	}
	var smallLib bool
	if policy.Passive() && libTally.active {
		smallLib = libTally.countFor(targetLevel) <= smallPluginLibraryMax
	} else {
		smallLib, err = s.libraryHasAtMostItems(ctx, itemWhere, itemArgs, smallPluginLibraryMax)
		if err != nil {
			return nil, err
		}
	}

	fd, found := fieldsByKey[fieldKey]
	if !found {
		return []FacetBucket{}, nil
	}
	fieldType := fd.Type
	enumVals := fd.Enum

	args := append(append([]any(nil), itemArgs...), fieldKey)
	switch fieldType {
	case "people":
		if policy.Passive() && libTally.active {
			if err := s.requirePersonTallies(ctx, libraryID); err != nil {
				return nil, err
			}
			if libTally.countFor(targetLevel) == 0 {
				return []FacetBucket{}, nil
			}
			orderBy := `cnt DESC, label_lower ASC, label ASC, v_int ASC`
			if store.DialectOf(s.db) == store.Postgres {
				orderBy = `cnt DESC, left(label_lower, 256) ASC, label_lower ASC, label ASC, v_int ASC`
			}
			qSQL := `SELECT label, cnt FROM plugin_item_person_tally WHERE library_id = ? AND level = ? AND field = ? ORDER BY ` + orderBy
			qArgs := []any{int64(libraryID), targetLevel, fieldKey}
			if !smallLib {
				qSQL += ` LIMIT 400`
			}
			rows, err := s.catalogueReader(ctx).QueryContext(ctx, qSQL, qArgs...)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var out []FacetBucket
			for rows.Next() {
				var name string
				var cnt int
				if err := rows.Scan(&name, &cnt); err != nil {
					return nil, err
				}
				name = strings.TrimSpace(name)
				if name != "" && cnt > 0 {
					out = append(out, FacetBucket{ID: name, Label: name, Count: cnt})
				}
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
			sort.SliceStable(out, func(i, j int) bool { return facetNameLess(out[i].Label, out[j].Label) })
			if out == nil {
				return []FacetBucket{}, nil
			}
			return out, nil
		}
		if !smallLib {
			return s.scanPeopleBucketsLarge(ctx, fieldKey, fieldDrivenWhere, itemArgs)
		}
		rows, err := s.catalogueReader(ctx).QueryContext(ctx, `SELECT MIN(f.v_text), COUNT(DISTINCT f.item_ref) FROM plugin_item_fields f JOIN plugin_items i ON i.item_ref = f.item_ref WHERE `+itemWhere+` AND f.field = ? AND f.v_int <> 0 AND f.v_int > 0 AND f.v_text <> '' GROUP BY f.v_int`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []FacetBucket
		for rows.Next() {
			var name string
			var cnt int
			if err := rows.Scan(&name, &cnt); err != nil {
				return nil, err
			}
			name = strings.TrimSpace(name)
			if name != "" && cnt > 0 {
				out = append(out, FacetBucket{ID: name, Label: name, Count: cnt})
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		sort.SliceStable(out, func(i, j int) bool { return facetNameLess(out[i].Label, out[j].Label) })
		if out == nil {
			return []FacetBucket{}, nil
		}
		return out, nil
	default:
		if policy.Passive() && libTally.active {
			if libTally.countFor(targetLevel) == 0 {
				return []FacetBucket{}, nil
			}
			orderBy := `cnt DESC, v_lower ASC, v_text ASC`
			if store.DialectOf(s.db) == store.Postgres {
				orderBy = `cnt DESC, left(v_lower, 256) ASC, v_lower ASC, v_text ASC`
			}
			qArgs := []any{int64(libraryID), targetLevel, fieldKey}
			qSQL := `SELECT v_text, cnt FROM plugin_item_field_tally WHERE library_id = ? AND level = ? AND field = ?` +
				facetPickerPredicate("v_text", fd.FacetValues, &qArgs) + " ORDER BY " + orderBy
			if !smallLib {
				qSQL += ` LIMIT 400`
			}
			rows, err := s.catalogueReader(ctx).QueryContext(ctx, qSQL, qArgs...)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var raw []FacetCount
			for rows.Next() {
				var v string
				var cnt int
				if err := rows.Scan(&v, &cnt); err != nil {
					return nil, err
				}
				if v != "" && cnt > 0 {
					raw = append(raw, FacetCount{Value: v, Count: cnt})
				}
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
			orderFacetValues(raw, fieldType, enumVals)
			out := make([]FacetBucket, 0, len(raw))
			for _, fc := range raw {
				out = append(out, FacetBucket{ID: fc.Value, Label: fc.Value, Count: fc.Count})
			}
			return out, nil
		}
		if !smallLib {
			raw, err := s.scanFieldTextCountsLarge(ctx, fieldKey, fieldDrivenWhere, itemArgs, 2001, fd.FacetValues...)
			if err != nil {
				return nil, err
			}
			orderFacetValues(raw, fieldType, enumVals)
			out := make([]FacetBucket, 0, len(raw))
			for _, fc := range raw {
				out = append(out, FacetBucket{ID: fc.Value, Label: fc.Value, Count: fc.Count})
			}
			return out, nil
		}
		pickerSQL := facetPickerPredicate("f.v_text", fd.FacetValues, &args)
		rows, err := s.catalogueReader(ctx).QueryContext(ctx, `SELECT f.v_text, COUNT(*) FROM plugin_item_fields f JOIN plugin_items i ON i.item_ref = f.item_ref WHERE `+itemWhere+` AND f.field = ? AND f.v_text <> ''`+pickerSQL+` GROUP BY f.v_text`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var raw []FacetCount
		for rows.Next() {
			var fc FacetCount
			if err := rows.Scan(&fc.Value, &fc.Count); err != nil {
				return nil, err
			}
			if fc.Value != "" && fc.Count > 0 {
				raw = append(raw, fc)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		orderFacetValues(raw, fieldType, enumVals)
		out := make([]FacetBucket, 0, len(raw))
		for _, fc := range raw {
			out = append(out, FacetBucket{ID: fc.Value, Label: fc.Value, Count: fc.Count})
		}
		return out, nil
	}
}

func (s *Service) scanFieldTextCountsLarge(ctx context.Context, fieldKey, fieldDrivenWhere string, itemArgs []any, countCap int, pickerValues ...string) ([]FacetCount, error) {
	pg := store.DialectOf(s.db) == store.Postgres
	first, next := "f.v_text > ''", "f.v_text > distinct_vals.val"
	order, match := "f.v_text", "f.v_text = distinct_vals.val"
	if pg {
		first = "left(f.v_text, 256) > ''"
		next = "left(f.v_text, 256) >= left(distinct_vals.val, 256) AND (left(f.v_text, 256) > left(distinct_vals.val, 256) OR f.v_text > distinct_vals.val)"
		order = "left(f.v_text, 256), f.v_text"
		match = "left(f.v_text, 256) = left(distinct_vals.val, 256) AND " + match
	}
	qArgs := make([]any, 0, 4+len(itemArgs)+len(pickerValues))
	var distinctSQL string
	if len(pickerValues) == 0 {
		distinctSQL = `
WITH RECURSIVE distinct_vals(val, n) AS (
	SELECT (SELECT f.v_text FROM plugin_item_fields f WHERE f.field = ? AND ` + first + ` ORDER BY ` + order + ` LIMIT 1), 1
	UNION ALL
	SELECT (SELECT f.v_text FROM plugin_item_fields f WHERE f.field = ? AND ` + next + ` ORDER BY ` + order + ` LIMIT 1), distinct_vals.n + 1
	FROM distinct_vals WHERE distinct_vals.val IS NOT NULL AND distinct_vals.n < 400
)`
		qArgs = append(qArgs, fieldKey, fieldKey)
	} else {
		values := make([]string, len(pickerValues))
		for i, value := range pickerValues {
			values[i] = "(CAST(? AS TEXT))"
			qArgs = append(qArgs, value)
		}
		distinctSQL = "WITH distinct_vals(val) AS (VALUES " + strings.Join(values, ",") + ")"
	}
	qArgs = append(qArgs, fieldKey)
	qArgs = append(qArgs, itemArgs...)
	qArgs = append(qArgs, countCap)
	querySQL := distinctSQL + `
SELECT val, (
	SELECT COUNT(*) FROM (
		SELECT 1 FROM plugin_item_fields f
		JOIN plugin_items i ON i.item_ref = f.item_ref
		WHERE f.field = ? AND ` + match + ` AND ` + fieldDrivenWhere + `
		LIMIT ?
	) s
)
FROM distinct_vals
WHERE val IS NOT NULL`
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, querySQL, qArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FacetCount
	for rows.Next() {
		var fc FacetCount
		if err := rows.Scan(&fc.Value, &fc.Count); err != nil {
			return nil, err
		}
		if fc.Value != "" && fc.Count > 0 {
			out = append(out, fc)
		}
	}
	return out, rows.Err()
}

type personBucketCandidate struct {
	pid   int64
	label string
	count int
}

func (s *Service) scanPeopleCandidatesLarge(ctx context.Context, fieldKey, fieldDrivenWhere string, itemArgs []any, countCap int) ([]personBucketCandidate, error) {
	minPID := core.PluginPersonIDBase
	maxPID := core.PluginPersonIDBase + core.PluginPersonIDSpan
	qArgs := make([]any, 0, 9+2*len(itemArgs))
	qArgs = append(qArgs, fieldKey, minPID, maxPID, fieldKey, maxPID)
	qArgs = append(qArgs, fieldKey)
	qArgs = append(qArgs, itemArgs...)
	qArgs = append(qArgs, countCap)
	qArgs = append(qArgs, fieldKey)
	qArgs = append(qArgs, itemArgs...)
	qArgs = append(qArgs, countCap)
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, `
WITH RECURSIVE distinct_pids(pid, n) AS (
	SELECT (SELECT f.v_int FROM plugin_item_fields f WHERE f.field = ? AND f.v_int <> 0 AND f.v_int > ? AND f.v_int < ? ORDER BY f.v_int ASC LIMIT 1), 1
	UNION ALL
	SELECT (SELECT f.v_int FROM plugin_item_fields f WHERE f.field = ? AND f.v_int <> 0 AND f.v_int > distinct_pids.pid AND f.v_int < ? ORDER BY f.v_int ASC LIMIT 1), distinct_pids.n + 1
	FROM distinct_pids
	WHERE distinct_pids.pid IS NOT NULL AND distinct_pids.n < 400
)
SELECT pid,
	COALESCE((
		SELECT MIN(sub.v_text) FROM (
			SELECT f.v_text FROM plugin_item_fields f
			JOIN plugin_items i ON i.item_ref = f.item_ref
			WHERE f.field = ? AND f.v_int <> 0 AND f.v_int = distinct_pids.pid AND f.v_text <> '' AND `+fieldDrivenWhere+`
			LIMIT ?
		) sub
	), ''),
	(
		SELECT COUNT(*) FROM (
			SELECT DISTINCT f.item_ref FROM plugin_item_fields f
			JOIN plugin_items i ON i.item_ref = f.item_ref
			WHERE f.field = ? AND f.v_int <> 0 AND f.v_int = distinct_pids.pid AND f.v_text <> '' AND `+fieldDrivenWhere+`
			LIMIT ?
		) sub2
	)
FROM distinct_pids
WHERE pid IS NOT NULL`, qArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []personBucketCandidate
	for rows.Next() {
		var pid int64
		var label string
		var cnt int
		if err := rows.Scan(&pid, &label, &cnt); err != nil {
			return nil, err
		}
		clean := strings.TrimSpace(label)
		if clean != "" && cnt > 0 {
			out = append(out, personBucketCandidate{pid: pid, label: clean, count: cnt})
		}
	}
	return out, rows.Err()
}

func (s *Service) scanPeopleBucketsLarge(ctx context.Context, fieldKey, fieldDrivenWhere string, itemArgs []any) ([]FacetBucket, error) {
	cands, err := s.scanPeopleCandidatesLarge(ctx, fieldKey, fieldDrivenWhere, itemArgs, 2001)
	if err != nil {
		return nil, err
	}
	out := make([]FacetBucket, 0, len(cands))
	for _, c := range cands {
		out = append(out, FacetBucket{ID: c.label, Label: c.label, Count: c.count})
	}
	sort.SliceStable(out, func(i, j int) bool { return facetNameLess(out[i].Label, out[j].Label) })
	return out, nil
}

func niceIntBucketStep(minVal, maxVal int64, targetBuckets int64) int64 {
	if targetBuckets <= 0 {
		targetBuckets = 10
	}
	span := float64(uint64(maxVal)-uint64(minVal)) + 1
	if span <= float64(targetBuckets) {
		return 1
	}
	raw := span / float64(targetBuckets)
	exp := math.Pow(10, math.Floor(math.Log10(raw)))
	if exp < 1 {
		exp = 1
	}
	for _, mult := range []float64{1, 2, 5, 10} {
		cand := mult * exp
		if cand >= raw {
			if cand > float64(math.MaxInt64/2) {
				return math.MaxInt64 / 2
			}
			step := int64(cand)
			if step < 1 {
				return 1
			}
			return step
		}
	}
	return 1
}

// orderFacetValues orders a facet page for reading. Numbers keep the most
// common first; labels read alphabetically; an enum follows its declaration.
func orderFacetValues(values []FacetCount, fieldType string, enum []string) {
	switch fieldType {
	case "enum":
		rank := make(map[string]int, len(enum))
		for i, v := range enum {
			rank[v] = i
		}
		sort.SliceStable(values, func(i, j int) bool {
			ri, iok := rank[values[i].Value]
			rj, jok := rank[values[j].Value]
			if iok != jok {
				return iok
			}
			if iok {
				return ri < rj
			}
			return facetNameLess(values[i].Value, values[j].Value)
		})
	case "string", "strings", "bool", "people":
		sort.SliceStable(values, func(i, j int) bool { return facetNameLess(values[i].Value, values[j].Value) })
	}
}

func facetNameLess(a, b string) bool {
	if la, lb := strings.ToLower(a), strings.ToLower(b); la != lb {
		return la < lb
	}
	return a < b
}

func envelopeFacet(key string) bool {
	return key == "year" || key == "released" || key == "rating"
}

func hasActiveFacets(facets map[string][]string) bool {
	for k, vals := range facets {
		if strings.TrimSpace(k) == "" {
			continue
		}
		for _, v := range vals {
			if strings.TrimSpace(v) != "" {
				return true
			}
		}
	}
	return false
}

func hasActiveAnyGroups(groups []core.KindBrowseFacetGroup) bool {
	for _, g := range groups {
		if len(activeAnyGroupAlts(g)) > 0 {
			return true
		}
	}
	return false
}

// facetMode selects how one facet map's values combine within a field:
// any of them (OR), all of them (one predicate per value), or none of
// them (negated). Fields always combine with AND.
type facetMode int

const (
	facetAny facetMode = iota
	facetAll
	facetNone
)

func checkFacetValueBound(anyGroups []core.KindBrowseFacetGroup, maps ...map[string][]string) error {
	if len(anyGroups) > MaxBrowseAnyGroups {
		return fmt.Errorf("pluginitems: facet anyGroups exceed %d per query", MaxBrowseAnyGroups)
	}
	total := 0
	for _, facets := range maps {
		for _, vals := range facets {
			total += len(vals)
			if total > MaxBrowseFacetValues {
				return fmt.Errorf("pluginitems: facet values exceed %d per query", MaxBrowseFacetValues)
			}
		}
	}
	alts := 0
	for _, g := range anyGroups {
		total += len(g.Values)
		alts += len(g.Any)
		if alts > MaxBrowseFacetValues {
			return fmt.Errorf("pluginitems: facet anyGroups alternatives exceed %d per query", MaxBrowseFacetValues)
		}
		for _, alt := range g.Any {
			total += len(alt.Values)
		}
		if total > MaxBrowseFacetValues {
			return fmt.Errorf("pluginitems: facet values exceed %d per query", MaxBrowseFacetValues)
		}
	}
	return nil
}

func cleanFacetValues(vals []string) []string {
	var clean []string
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			clean = append(clean, v)
		}
	}
	return clean
}

func sortedFacetKeys(facets map[string][]string) []string {
	keys := make([]string, 0, len(facets))
	for k := range facets {
		if strings.TrimSpace(k) != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// appendLibraryFacetMode emits libraryfilter facet predicates for one
// mode: any uses the map directly, all repeats the predicate per value,
// and none negates each field's predicate. When isPG is true, text facets
// include md5(f.v_text) so PostgreSQL seeks plugin_item_fields_pkey_idx
// directly while f.v_text IN (...) keeps equality exact.
func appendLibraryFacetMode(where *strings.Builder, args *[]any, facets map[string][]string, types map[string]string, mode facetMode, isPG bool) {
	if isPG {
		emitPGText := func(key string, cleanVals []string, negate bool) {
			op := "EXISTS"
			if negate {
				op = "NOT EXISTS"
			}
			where.WriteString(` AND ` + op + ` (SELECT 1 FROM plugin_item_fields f WHERE f.item_ref = i.item_ref AND f.field = ?`)
			*args = append(*args, key)
			appendPGMD5In(where, args, "f.v_text", cleanVals)
			where.WriteString(`)`)
		}
		for _, key := range sortedFacetKeys(facets) {
			cleanVals := cleanFacetValues(facets[key])
			if len(cleanVals) == 0 {
				continue
			}
			ftype := types[key]
			base, isDateDecade := libraryfilter.SplitDateDecadeFacet(key)
			isTextFacet := !(key == "decade" && types["decade"] == "") &&
				!(isDateDecade && types[base] == "date") &&
				!envelopeFacet(key) &&
				ftype != "int" && ftype != "date" && ftype != "duration" && ftype != "float" && ftype != "people" &&
				!(ftype == "" && browseAllIntRanges(cleanVals))
			if isTextFacet {
				switch mode {
				case facetAny:
					emitPGText(key, cleanVals, false)
				case facetAll:
					for _, v := range cleanVals {
						emitPGText(key, []string{v}, false)
					}
				case facetNone:
					emitPGText(key, cleanVals, true)
				}
				continue
			}
			appendLibraryFacetMode(where, args, map[string][]string{key: cleanVals}, types, mode, false)
		}
		return
	}
	switch mode {
	case facetAny:
		libraryfilter.AppendPluginFacetClauses(where, args, facets, types)
	case facetAll:
		for _, key := range sortedFacetKeys(facets) {
			for _, v := range cleanFacetValues(facets[key]) {
				libraryfilter.AppendPluginFacetClauses(where, args, map[string][]string{key: {v}}, types)
			}
		}
	case facetNone:
		for _, key := range sortedFacetKeys(facets) {
			cleanVals := cleanFacetValues(facets[key])
			if len(cleanVals) == 0 {
				continue
			}
			var tmp strings.Builder
			var tmpArgs []any
			libraryfilter.AppendPluginFacetClauses(&tmp, &tmpArgs, map[string][]string{key: cleanVals}, types)
			clause := strings.TrimPrefix(tmp.String(), " AND ")
			if clause == "" || clause == "0=1" {
				continue
			}
			*args = append(*args, tmpArgs...)
			where.WriteString(` AND NOT (` + clause + `)`)
		}
	}
}

// appendFacets resolves field types only when a browse/search uses facets.
func (s *Service) appendFacets(ctx context.Context, lib core.LibraryID, where *strings.Builder, args *[]any, facets, allFacets, excludeFacets map[string][]string, anyGroups []core.KindBrowseFacetGroup) error {
	if err := checkFacetValueBound(anyGroups, facets, allFacets, excludeFacets); err != nil {
		return err
	}
	if !hasActiveFacets(facets) && !hasActiveFacets(allFacets) && !hasActiveFacets(excludeFacets) && !hasActiveAnyGroups(anyGroups) {
		return nil
	}
	rec, err := s.GetKindByLibrary(ctx, lib)
	if err != nil {
		return err
	}
	types := map[string]string{}
	for _, field := range rec.Decl.Fields {
		types[field.Key] = field.Type
	}
	isPG := store.DialectOf(s.db) == store.Postgres
	appendLibraryFacetMode(where, args, facets, types, facetAny, isPG)
	appendLibraryFacetMode(where, args, allFacets, types, facetAll, isPG)
	appendLibraryFacetMode(where, args, excludeFacets, types, facetNone, isPG)
	for _, g := range anyGroups {
		appendAnyGroupClause(where, args, types, g, isPG)
	}
	return nil
}

type browseClauseKind uint8

const (
	clauseText browseClauseKind = iota
	clauseInt
	clauseFloat
	clauseDateDecade
	clausePeople
	clausePersonID
	clauseEnvelope
	clauseDisjunction
)

type browseFacetClause struct {
	kind         browseClauseKind
	key          string
	ftype        string
	vals         []string
	pids         []int64
	peopleFields []string
	disjuncts    []fieldDisjunct
	alternatives []browseFacetClause
	defaultPart  string
	negate       bool
	singleValued bool
	isRange      bool
	estCount     int
}

func appendUniqueInt64s(dst, src []int64) []int64 {
	if len(src) == 0 {
		return dst
	}
	var seen map[int64]struct{}
	if len(dst) > 0 {
		seen = make(map[int64]struct{}, len(dst)+len(src))
		for _, v := range dst {
			seen[v] = struct{}{}
		}
	}
	for _, v := range src {
		if seen != nil {
			if _, dup := seen[v]; dup {
				continue
			}
			seen[v] = struct{}{}
		} else if len(src) > 1 {
			seen = make(map[int64]struct{}, len(src))
			seen[v] = struct{}{}
		}
		dst = append(dst, v)
	}
	return dst
}

func parsePeopleFacetIDs(vals []string) []int64 {
	var pids []int64
	for _, v := range vals {
		var pid int64
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && core.IsPluginPersonID(n) {
			pid = n
		} else if p := core.PluginPersonID(v); p > 0 {
			pid = p
		}
		if pid > 0 {
			pids = appendUniqueInt64s(pids, []int64{pid})
		}
	}
	return pids
}

func collectBrowseFieldClauses(q BrowseQuery, types map[string]string, peopleFields []string) ([]browseFacetClause, bool) {
	var clauses []browseFacetClause
	if q.PersonID > 0 {
		if !core.IsPluginPersonID(q.PersonID) || len(peopleFields) == 0 {
			return nil, true
		}
		clauses = append(clauses, browseFacetClause{
			kind:         clausePersonID,
			pids:         []int64{q.PersonID},
			peopleFields: peopleFields,
			estCount:     -1,
		})
	}

	addOne := func(key string, vals []string, negate bool) bool {
		c, skip, impossible := buildBrowseFacetClause(types, key, vals, negate)
		if impossible {
			return false
		}
		if !skip {
			clauses = append(clauses, c)
		}
		return true
	}

	for _, key := range sortedFacetKeys(q.Facets) {
		vals := dedupCleanValues(q.Facets[key])
		if len(vals) == 0 {
			continue
		}
		if !addOne(key, vals, false) {
			return nil, true
		}
	}
	for _, key := range sortedFacetKeys(q.AllFacets) {
		vals := dedupCleanValues(q.AllFacets[key])
		if len(vals) == 0 {
			continue
		}
		if isSingleValuedTextType(types[key]) && len(vals) > 1 {
			return nil, true
		}
		for _, v := range vals {
			if !addOne(key, []string{v}, false) {
				return nil, true
			}
		}
	}
	for _, g := range q.AnyGroups {
		alts := activeAnyGroupAlts(g)
		switch len(alts) {
		case 0:
			continue
		case 1:
			if !addOne(alts[0].Field, dedupCleanValues(alts[0].Values), false) {
				return nil, true
			}
		default:
			group := browseFacetClause{kind: clauseDisjunction, estCount: -1}
			for _, alt := range alts {
				c, skip, impossible := buildBrowseFacetClause(types, alt.Field, dedupCleanValues(alt.Values), false)
				if !skip && !impossible {
					group.alternatives = append(group.alternatives, c)
				}
			}
			if len(group.alternatives) == 0 {
				return nil, true
			}
			clauses = append(clauses, group)
		}
	}
	for _, key := range sortedFacetKeys(q.ExcludeFacets) {
		vals := dedupCleanValues(q.ExcludeFacets[key])
		if len(vals) == 0 {
			continue
		}
		if !addOne(key, vals, true) {
			return nil, true
		}
	}
	return clauses, false
}

func buildBrowseFacetClause(types map[string]string, key string, vals []string, negate bool) (browseFacetClause, bool, bool) {
	if (key == "decade" && types["decade"] == "") || envelopeFacet(key) {
		return browseFacetClause{
			kind:     clauseEnvelope,
			key:      key,
			ftype:    types[key],
			vals:     vals,
			negate:   negate,
			estCount: -1,
		}, false, false
	}
	if base, ok := libraryfilter.SplitDateDecadeFacet(key); ok && types[base] == "date" {
		disjuncts := buildDateDecadeDisjuncts(vals)
		if len(disjuncts) == 0 {
			return browseFacetClause{}, true, !negate
		}
		return browseFacetClause{
			kind:        clauseDateDecade,
			key:         base,
			ftype:       "date",
			vals:        vals,
			disjuncts:   disjuncts,
			defaultPart: `(f.v_text = '' OR f.v_int <> 0)`,
			negate:      negate,
			isRange:     true,
			estCount:    -1,
		}, false, false
	}
	ftype := types[key]
	switch ftype {
	case "int", "date", "duration":
		disjuncts, isRange := buildIntFieldDisjuncts(ftype, vals)
		if len(disjuncts) == 0 {
			return browseFacetClause{}, true, !negate
		}
		return browseFacetClause{
			kind:        clauseInt,
			key:         key,
			ftype:       ftype,
			vals:        vals,
			disjuncts:   disjuncts,
			defaultPart: `(f.v_text = '' OR f.v_int <> 0)`,
			negate:      negate,
			isRange:     isRange,
			estCount:    -1,
		}, false, false
	case "float":
		disjuncts, isRange := buildFloatFieldDisjuncts(vals)
		if len(disjuncts) == 0 {
			return browseFacetClause{}, true, !negate
		}
		return browseFacetClause{
			kind:        clauseFloat,
			key:         key,
			ftype:       ftype,
			vals:        vals,
			disjuncts:   disjuncts,
			defaultPart: `f.v_text = ''`,
			negate:      negate,
			isRange:     isRange,
			estCount:    -1,
		}, false, false
	case "people":
		pids := parsePeopleFacetIDs(vals)
		if len(pids) == 0 {
			return browseFacetClause{}, true, !negate
		}
		return browseFacetClause{
			kind:     clausePeople,
			key:      key,
			ftype:    ftype,
			vals:     vals,
			pids:     pids,
			negate:   negate,
			estCount: -1,
		}, false, false
	default:
		if ftype == "" && browseAllIntRanges(vals) {
			disjuncts, isRange := buildIntFieldDisjuncts("int", vals)
			if len(disjuncts) == 0 {
				return browseFacetClause{}, true, !negate
			}
			return browseFacetClause{
				kind:        clauseInt,
				key:         key,
				ftype:       "int",
				vals:        vals,
				disjuncts:   disjuncts,
				defaultPart: `(f.v_text = '' OR f.v_int <> 0)`,
				negate:      negate,
				isRange:     isRange,
				estCount:    -1,
			}, false, false
		}
		return browseFacetClause{
			kind:         clauseText,
			key:          key,
			ftype:        ftype,
			vals:         vals,
			negate:       negate,
			singleValued: isSingleValuedTextType(ftype),
			estCount:     -1,
		}, false, false
	}
}

func clauseValCount(c browseFacetClause) int {
	switch c.kind {
	case clausePeople:
		return len(c.pids)
	case clausePersonID:
		return len(c.peopleFields)
	default:
		return len(c.vals)
	}
}

// pickBrowseDriver chooses the narrowest positive plugin_item_fields clause
// to drive both the page and count queries, using O(1) stored tallies when
// available and falling back to shape heuristics (single-value exact equality
// before multi-value or range filters) when tallies are absent or untallied.
func pickBrowseDriver(clauses []browseFacetClause, tally browseTallyInfo) (bestIdx int, empty bool) {
	bestIdx = -1
	for i := range clauses {
		c := &clauses[i]
		// A disjunction has no estimate for the union of its alternatives.
		if c.negate || c.kind == clauseEnvelope || c.kind == clauseDisjunction {
			continue
		}
		if tally.talliesActive {
			switch c.kind {
			case clauseText:
				if isTalliedTextType(c.ftype) {
					sum := 0
					for _, v := range c.vals {
						sum += tally.textCounts[browseTextTallyKey{field: c.key, val: v}]
					}
					if sum == 0 {
						return -1, true
					}
					c.estCount = sum
				}
			case clausePeople:
				if tally.personCounts != nil {
					sum := 0
					for _, pid := range c.pids {
						sum += tally.personCounts[browsePersonTallyKey{field: c.key, pid: pid}]
					}
					c.estCount = sum
				}
			case clausePersonID:
				if tally.personCounts != nil {
					sum := 0
					for _, fk := range c.peopleFields {
						sum += tally.personCounts[browsePersonTallyKey{field: fk, pid: c.pids[0]}]
					}
					c.estCount = sum
				}
			}
		}
		if bestIdx < 0 || betterBrowseDriver(*c, clauses[bestIdx], tally.libTotal) {
			bestIdx = i
		}
	}
	return bestIdx, false
}

// betterBrowseDriver reports whether candidate a is strictly preferable to b
// as the driving positive facet.
func betterBrowseDriver(a, b browseFacetClause, libTotal int) bool {
	const narrowTallyCeiling = 20_000
	isBroadTallied := func(est int) bool {
		return est > narrowTallyCeiling && (libTotal <= 0 || est*10 > libTotal)
	}
	isSingleExact := func(c browseFacetClause) bool {
		return !c.isRange && clauseValCount(c) == 1
	}

	aTallied := a.estCount >= 0
	bTallied := b.estCount >= 0
	switch {
	case aTallied && bTallied:
		if a.estCount != b.estCount {
			return a.estCount < b.estCount
		}
		if aSingle, bSingle := isSingleExact(a), isSingleExact(b); aSingle != bSingle {
			return aSingle
		}
		if a.singleValued != b.singleValued {
			return a.singleValued
		}
		return false
	case aTallied && !bTallied:
		// A known-narrow tallied facet always beats an untallied filter. If the
		// tallied facet is very broad (>20k and >10% of the library), prefer an
		// untallied single-value exact equality (e.g. episodes = 42), while
		// still beating untallied ranges.
		if isBroadTallied(a.estCount) && isSingleExact(b) {
			return false
		}
		return true
	case !aTallied && bTallied:
		return isBroadTallied(b.estCount) && isSingleExact(a)
	default:
		if a.isRange != b.isRange {
			return !a.isRange
		}
		aN, bN := clauseValCount(a), clauseValCount(b)
		if aN != bN {
			return aN < bN
		}
		if a.singleValued != b.singleValued {
			return a.singleValued
		}
		return false
	}
}

func buildClauseDriverSQL(c browseFacetClause, isPG bool) (string, []any) {
	var sqlBuf strings.Builder
	var args []any
	switch c.kind {
	case clauseText:
		args = append(args, c.key)
		sqlBuf.WriteString(`SELECT DISTINCT f.item_ref FROM plugin_item_fields f WHERE f.field = ?`)
		if !isPG && len(c.vals) == 1 {
			sqlBuf.WriteString(` AND f.v_text = ?`)
			args = append(args, c.vals[0])
		} else {
			libraryfilter.AppendPluginTextMatch(&sqlBuf, &args, c.vals, isPG)
		}
	case clausePeople:
		args = append(args, c.key)
		if len(c.pids) == 1 {
			args = append(args, c.pids[0])
			sqlBuf.WriteString(`SELECT DISTINCT f.item_ref FROM plugin_item_fields f WHERE f.field = ? AND f.v_int <> 0 AND f.v_int = ?`)
		} else {
			ph := make([]string, len(c.pids))
			for i, pid := range c.pids {
				ph[i] = "?"
				args = append(args, pid)
			}
			sqlBuf.WriteString(`SELECT DISTINCT f.item_ref FROM plugin_item_fields f WHERE f.field = ? AND f.v_int <> 0 AND f.v_int IN (` + strings.Join(ph, ", ") + `)`)
		}
	case clausePersonID:
		if len(c.peopleFields) == 1 {
			args = append(args, c.peopleFields[0], c.pids[0])
			sqlBuf.WriteString(`SELECT DISTINCT f.item_ref FROM plugin_item_fields f WHERE f.field = ? AND f.v_int <> 0 AND f.v_int = ?`)
		} else {
			ph := make([]string, len(c.peopleFields))
			for i, fk := range c.peopleFields {
				ph[i] = "?"
				args = append(args, fk)
			}
			args = append(args, c.pids[0])
			sqlBuf.WriteString(`SELECT DISTINCT f.item_ref FROM plugin_item_fields f WHERE f.field IN (` + strings.Join(ph, ", ") + `) AND f.v_int <> 0 AND f.v_int = ?`)
		}
	case clauseInt, clauseFloat, clauseDateDecade:
		predFor := func(d fieldDisjunct) string {
			if d.partialPred != "" {
				return d.partialPred
			}
			return c.defaultPart
		}
		if len(c.disjuncts) == 1 {
			args = append(args, c.key)
			args = append(args, c.disjuncts[0].args...)
			sqlBuf.WriteString(`SELECT DISTINCT f.item_ref FROM plugin_item_fields f WHERE f.field = ? AND ` + predFor(c.disjuncts[0]) + ` AND ` + c.disjuncts[0].sql)
		} else {
			for i, d := range c.disjuncts {
				if i > 0 {
					sqlBuf.WriteString(` UNION `)
				}
				args = append(args, c.key)
				args = append(args, d.args...)
				sqlBuf.WriteString(`SELECT f.item_ref FROM plugin_item_fields f WHERE f.field = ? AND ` + predFor(d) + ` AND ` + d.sql)
			}
		}
	}
	return sqlBuf.String(), args
}

// appendCorrelatedTextClause emits a correlated EXISTS or NOT EXISTS probe on
// plugin_item_fields(item_ref, field, ...) for text facets.
//   - On PostgreSQL, the LIMIT 1 subquery fence keeps the planner from
//     decorrelating the probe into a Parallel Seq Scan / Hash Semi Join under
//     cardinality skew; single-value probes use md5(v_text) to seek the 3rd
//     column of plugin_item_fields_pkey_idx, while multi-value IN lists match
//     (item_ref, field) directly to avoid hashing every value per item.
//   - On SQLite, multi-value IN lists prefix unary `+` onto f.v_text so SQLite
//     probes the covering PK (item_ref, field) once per item instead of probing
//     plugin_item_fields_lookup len(vals) times per item.
func appendCorrelatedTextClause(where *strings.Builder, args *[]any, fieldKey string, vals []string, negate, isPG bool) {
	if negate {
		where.WriteString(` AND NOT EXISTS (`)
	} else {
		where.WriteString(` AND EXISTS (`)
	}
	*args = append(*args, fieldKey)
	if isPG {
		where.WriteString(`SELECT 1 FROM (SELECT 1 FROM plugin_item_fields f WHERE f.item_ref = i.item_ref AND f.field = ?`)
		if len(vals) == 1 {
			appendPGMD5In(where, args, "f.v_text", vals)
		} else {
			ph := make([]string, len(vals))
			for i, v := range vals {
				ph[i] = "?"
				*args = append(*args, v)
			}
			where.WriteString(` AND f.v_text IN (` + strings.Join(ph, ", ") + `)`)
		}
		where.WriteString(` LIMIT 1) _s)`)
		return
	}
	if len(vals) == 1 {
		*args = append(*args, vals[0])
		where.WriteString(`SELECT 1 FROM plugin_item_fields f WHERE f.item_ref = i.item_ref AND f.field = ? AND f.v_text = ?)`)
		return
	}
	ph := make([]string, len(vals))
	for i, v := range vals {
		ph[i] = "?"
		*args = append(*args, v)
	}
	where.WriteString(`SELECT 1 FROM plugin_item_fields f WHERE f.item_ref = i.item_ref AND f.field = ? AND +f.v_text IN (` + strings.Join(ph, ", ") + `))`)
}

func appendBrowseClauseSQL(where *strings.Builder, args *[]any, c browseFacetClause, types map[string]string, isPG bool) {
	switch c.kind {
	case clauseEnvelope:
		mode := facetAny
		if c.negate {
			mode = facetNone
		}
		appendLibraryFacetMode(where, args, map[string][]string{c.key: c.vals}, types, mode, isPG)
	case clauseDisjunction:
		where.WriteString(" AND (")
		for i, alt := range c.alternatives {
			if i > 0 {
				where.WriteString(" OR ")
			}
			var predicate strings.Builder
			appendBrowseClauseSQL(&predicate, args, alt, types, isPG)
			where.WriteString("(" + strings.TrimPrefix(predicate.String(), " AND ") + ")")
		}
		where.WriteString(")")
	default:
		appendClauseExistsSQL(where, args, c, isPG)
	}
}

func appendClauseExistsSQL(where *strings.Builder, args *[]any, c browseFacetClause, isPG bool) {
	if c.kind == clauseText {
		appendCorrelatedTextClause(where, args, c.key, c.vals, c.negate, isPG)
		return
	}
	if c.negate {
		where.WriteString(` AND NOT EXISTS (`)
	} else {
		where.WriteString(` AND EXISTS (`)
	}
	if isPG {
		where.WriteString(`SELECT 1 FROM (SELECT 1 FROM plugin_item_fields f WHERE f.item_ref = i.item_ref AND `)
	} else {
		where.WriteString(`SELECT 1 FROM plugin_item_fields f WHERE f.item_ref = i.item_ref AND `)
	}

	switch c.kind {
	case clausePeople:
		*args = append(*args, c.key)
		if len(c.pids) == 1 {
			*args = append(*args, c.pids[0])
			where.WriteString(`f.field = ? AND f.v_int <> 0 AND f.v_int = ?`)
		} else {
			ph := make([]string, len(c.pids))
			for i, pid := range c.pids {
				ph[i] = "?"
				*args = append(*args, pid)
			}
			if isPG {
				where.WriteString(`f.field = ? AND f.v_int <> 0 AND f.v_int IN (` + strings.Join(ph, ", ") + `)`)
			} else {
				// Every pid is positive (> 0), so +f.v_int IN (...) implies
				// v_int <> 0 while steering SQLite onto the covering PK
				// (item_ref, field) instead of probing lookup_int N times.
				where.WriteString(`f.field = ? AND +f.v_int IN (` + strings.Join(ph, ", ") + `)`)
			}
		}
	case clausePersonID:
		if len(c.peopleFields) == 1 {
			*args = append(*args, c.peopleFields[0], c.pids[0])
			where.WriteString(`f.field = ? AND f.v_int <> 0 AND f.v_int = ?`)
		} else {
			ph := make([]string, len(c.peopleFields))
			for i, fk := range c.peopleFields {
				ph[i] = "?"
				*args = append(*args, fk)
			}
			*args = append(*args, c.pids[0])
			where.WriteString(`f.field IN (` + strings.Join(ph, ", ") + `) AND f.v_int <> 0 AND f.v_int = ?`)
		}
	case clauseInt, clauseFloat, clauseDateDecade:
		*args = append(*args, c.key)
		predFor := func(d fieldDisjunct) string {
			if d.partialPred != "" {
				return d.partialPred
			}
			return c.defaultPart
		}
		where.WriteString(`f.field = ? AND (`)
		for i, d := range c.disjuncts {
			if i > 0 {
				where.WriteString(` OR `)
			}
			where.WriteString(`(` + predFor(d) + ` AND ` + d.sql + `)`)
			*args = append(*args, d.args...)
		}
		where.WriteString(`)`)
	}

	if isPG {
		where.WriteString(` LIMIT 1) _s)`)
	} else {
		where.WriteString(`)`)
	}
}

type fieldDisjunct struct {
	sql         string
	args        []any
	partialPred string
}

func intRangePartialPred(lo, hi int64) string {
	if lo > 0 || hi < 0 {
		return `f.v_int <> 0`
	}
	return `(f.v_text = '' OR f.v_int <> 0)`
}

func buildDateDecadeDisjuncts(vals []string) []fieldDisjunct {
	var disjuncts []fieldDisjunct
	for _, v := range vals {
		if lo, hi, ok := libraryfilter.ParseDateDecadeBucket(v); ok {
			q, args := libraryfilter.DateBucketSQL("f.v_int", lo, hi)
			disjuncts = append(disjuncts, fieldDisjunct{
				sql:         q,
				args:        args,
				partialPred: `f.v_int <> 0`,
			})
		}
	}
	return disjuncts
}

func buildFloatFieldDisjuncts(vals []string) ([]fieldDisjunct, bool) {
	var disjuncts []fieldDisjunct
	var exactPh []string
	var exactArgs []any
	hasRange := false
	for _, v := range vals {
		if r, ok := libraryfilter.ParseFloatRange(v); ok {
			q, rargs := r.SQL(`f.v_real`)
			disjuncts = append(disjuncts, fieldDisjunct{
				sql:  q,
				args: rargs,
			})
			hasRange = true
			continue
		}
		n, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			continue
		}
		exactPh = append(exactPh, "?")
		exactArgs = append(exactArgs, n)
	}
	if len(exactPh) > 0 {
		disjuncts = append(disjuncts, fieldDisjunct{
			sql:  `f.v_real IN (` + strings.Join(exactPh, ", ") + `)`,
			args: exactArgs,
		})
	}
	return disjuncts, hasRange
}

func browseAllIntRanges(vals []string) bool {
	if len(vals) == 0 {
		return false
	}
	for _, v := range vals {
		if _, ok := libraryfilter.ParseIntRange(v); !ok {
			return false
		}
	}
	return true
}

func buildIntFieldDisjuncts(ftype string, vals []string) ([]fieldDisjunct, bool) {
	var disjuncts []fieldDisjunct
	var exactPh []string
	var exactArgs []any
	exactHasZero := false
	hasRange := false
	for _, v := range vals {
		if ftype == "duration" {
			if lo, hi, ok := libraryfilter.ParseDurationBucket(v); ok {
				if hi == math.MaxInt64 {
					disjuncts = append(disjuncts, fieldDisjunct{
						sql:         `f.v_int >= ?`,
						args:        []any{lo},
						partialPred: intRangePartialPred(lo, hi),
					})
				} else {
					disjuncts = append(disjuncts, fieldDisjunct{
						sql:         `f.v_int BETWEEN ? AND ?`,
						args:        []any{lo, hi},
						partialPred: intRangePartialPred(lo, hi),
					})
				}
				hasRange = true
				continue
			}
		}
		if ftype == "date" {
			if lo, hi, ok := libraryfilter.ParseDateYearBucket(v); ok {
				q, args := libraryfilter.DateBucketSQL("f.v_int", lo, hi)
				disjuncts = append(disjuncts, fieldDisjunct{
					sql:         q,
					args:        args,
					partialPred: `f.v_int <> 0`,
				})
				hasRange = true
				continue
			}
		}
		if r, ok := libraryfilter.ParseIntRange(v); ok {
			q, rargs := r.SQL(`f.v_int`)
			pred := `(f.v_text = '' OR f.v_int <> 0)`
			if r.ExcludesZero() {
				pred = `f.v_int <> 0`
			}
			disjuncts = append(disjuncts, fieldDisjunct{
				sql:         q,
				args:        rargs,
				partialPred: pred,
			})
			hasRange = true
			continue
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			continue
		}
		if n == 0 {
			exactHasZero = true
		}
		exactPh = append(exactPh, "?")
		exactArgs = append(exactArgs, n)
	}
	if len(exactPh) > 0 {
		pred := `f.v_int <> 0`
		if exactHasZero {
			pred = `(f.v_text = '' OR f.v_int <> 0)`
		}
		disjuncts = append(disjuncts, fieldDisjunct{
			sql:         `f.v_int IN (` + strings.Join(exactPh, ", ") + `)`,
			args:        exactArgs,
			partialPred: pred,
		})
	}
	return disjuncts, hasRange
}

func (s *Service) appendPersonFilter(ctx context.Context, lib core.LibraryID, where *strings.Builder, args *[]any, personID int64) (bool, error) {
	if !core.IsPluginPersonID(personID) {
		return false, nil
	}
	rec, err := s.GetKindByLibrary(ctx, lib)
	if err != nil {
		return false, err
	}
	pFields := declaredPeopleFields(rec.Decl)
	if len(pFields) == 0 {
		return false, nil
	}
	placeholders := make([]string, len(pFields))
	for i, fk := range pFields {
		placeholders[i] = "?"
		*args = append(*args, fk)
	}
	*args = append(*args, personID)
	where.WriteString(` AND EXISTS (SELECT 1 FROM plugin_item_fields pf WHERE pf.item_ref = i.item_ref AND pf.field IN (` + strings.Join(placeholders, ",") + `) AND pf.v_int <> 0 AND pf.v_int = ?)`)
	return true, nil
}

// FacetCollectionsQuery requests a single page of facet-backed collections
// ordered by item count (default) or bucket name, hydrating artwork only for
// the newest item of each bucket on the page in one batched query.
type FacetCollectionsQuery struct {
	LibraryID core.LibraryID
	Level     string
	Policy    *libraryfilter.Filter
	FieldKey  string
	Order     string // "count" (default) | "name"
	Query     string
	Offset    int
	Limit     int
}

// FacetCollection is one facet-backed collection bucket with its newest item.
type FacetCollection struct {
	ID              string         `json:"id"`
	Label           string         `json:"label"`
	Count           int            `json:"count"`
	NewestItem      *core.KindItem `json:"-"`
	CountLowerBound bool
}

// FacetCollectionsPage is a single page of facet collections.
type FacetCollectionsPage struct {
	Items      []FacetCollection
	More       bool
	Incomplete bool
}

// FacetCollections returns one page of facet buckets ordered most-items-first
// (default) or alphabetically by name (Order: "name"), resolving the newest
// visible item + artwork across the whole page in one batched lookup.
func (s *Service) FacetCollections(ctx context.Context, q FacetCollectionsQuery) (FacetCollectionsPage, error) {
	if s == nil || s.db == nil {
		return FacetCollectionsPage{}, fmt.Errorf("pluginitems: nil service")
	}
	fieldKey := strings.TrimSpace(q.FieldKey)
	if q.LibraryID <= 0 || fieldKey == "" {
		return FacetCollectionsPage{}, fmt.Errorf("pluginitems: library_id and field_key are required")
	}
	trimmedQuery := strings.TrimSpace(q.Query)
	terms := foldQueryTerms(trimmedQuery)
	if trimmedQuery != "" && len(terms) == 0 {
		return FacetCollectionsPage{Items: []FacetCollection{}}, nil
	}
	ctx, done, err := s.beginCatalogueRead(ctx)
	if err != nil {
		return FacetCollectionsPage{}, err
	}
	defer done()
	rec, err := s.GetKindByLibrary(ctx, q.LibraryID)
	if err != nil {
		return FacetCollectionsPage{}, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := max(q.Offset, 0)
	orderByName := strings.EqualFold(strings.TrimSpace(q.Order), "name")

	targetLevel := effectiveRootLevel(rec, q.Level)

	fieldTypes := make(map[string]string, len(rec.Decl.Fields))
	var fieldType string
	var pickerValues []string
	for _, fd := range rec.Decl.Fields {
		fieldTypes[fd.Key] = fd.Type
		if fd.Key == fieldKey {
			fieldType = fd.Type
			pickerValues = fd.FacetValues
		}
	}
	base, _ := libraryfilter.SplitDateDecadeFacet(fieldKey)
	tally := numericTally(q.LibraryID, targetLevel, fieldKey, fieldType, fieldTypes[base])
	if tally.kind != "" {
		if targetLevel == "" {
			return FacetCollectionsPage{Items: []FacetCollection{}}, nil
		}
		return s.numericTallyCollections(ctx, tally, q.Policy, orderByName, terms, offset, limit)
	}

	itemWhere, fieldDrivenWhere, itemArgs, err := s.buildRootItemPredicates(ctx, rec, q.Level, q.Policy)
	if err != nil {
		return FacetCollectionsPage{}, err
	}
	var libTally libraryTallyState
	if q.Policy.Passive() {
		libTally, err = s.libraryTally(ctx, q.LibraryID)
		if err != nil {
			return FacetCollectionsPage{}, err
		}
	}
	var smallLib bool
	if q.Policy.Passive() && libTally.active {
		smallLib = libTally.countFor(targetLevel) <= smallPluginLibraryMax
	} else {
		smallLib, err = s.libraryHasAtMostItems(ctx, itemWhere, itemArgs, smallPluginLibraryMax)
		if err != nil {
			return FacetCollectionsPage{}, err
		}
	}

	isEnv := envelopeFacet(fieldKey) || (fieldKey == "decade" && fieldType == "")
	isDateDecade := false
	if base, ok := libraryfilter.SplitDateDecadeFacet(fieldKey); ok && fieldTypes[base] == "date" {
		isDateDecade = true
	}
	if !isEnv && !isDateDecade && fieldType == "" {
		return FacetCollectionsPage{Items: []FacetCollection{}}, nil
	}

	var pageBuckets []FacetBucket
	var pagePersonIDs []int64
	var pageRepRefs []string
	more := false

	isPG := store.DialectOf(s.db) == store.Postgres
	switch {
	case !isEnv && !isDateDecade && fieldType == "people":
		if q.Policy.Passive() && libTally.active {
			if err := s.requirePersonTallies(ctx, q.LibraryID); err != nil {
				return FacetCollectionsPage{}, err
			}
			if libTally.countFor(targetLevel) == 0 {
				break
			}
			var tallyWhere strings.Builder
			tallyWhere.WriteString(`library_id = ? AND level = ? AND field = ?`)
			tallyArgs := []any{int64(q.LibraryID), targetLevel, fieldKey}
			appendFoldedWordPrefixCol(&tallyWhere, &tallyArgs, "label_fold", terms)
			orderClause := `cnt DESC, label_lower ASC, label ASC, v_int ASC`
			if isPG {
				orderClause = `cnt DESC, left(label_lower, 256) ASC, label_lower ASC, label ASC, v_int ASC`
			}
			if orderByName {
				orderClause = `label_lower ASC, label ASC, v_int ASC`
				if isPG {
					orderClause = `left(label_lower, 256) ASC, label_lower ASC, label ASC, v_int ASC`
				}
			}
			tallyArgs = append(tallyArgs, limit+1, offset)
			rows, err := s.catalogueReader(ctx).QueryContext(ctx,
				`SELECT v_int, label, cnt, rep_ref
				 FROM plugin_item_person_tally
				 WHERE `+tallyWhere.String()+`
				 ORDER BY `+orderClause+`
				 LIMIT ? OFFSET ?`, tallyArgs...)
			if err != nil {
				return FacetCollectionsPage{}, err
			}
			for rows.Next() {
				var pid int64
				var label, repRef string
				var cnt int
				if err := rows.Scan(&pid, &label, &cnt, &repRef); err != nil {
					rows.Close()
					return FacetCollectionsPage{}, err
				}
				label = strings.TrimSpace(label)
				if label != "" && cnt > 0 {
					pageBuckets = append(pageBuckets, FacetBucket{ID: label, Label: label, Count: cnt})
					pagePersonIDs = append(pagePersonIDs, pid)
					pageRepRefs = append(pageRepRefs, repRef)
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return FacetCollectionsPage{}, err
			}
			rows.Close()
			if len(pageBuckets) > limit {
				pageBuckets = pageBuckets[:limit]
				pagePersonIDs = pagePersonIDs[:limit]
				pageRepRefs = pageRepRefs[:limit]
				more = true
			}
			break
		}
		if !smallLib && len(terms) == 0 {
			cands, err := s.scanPeopleCandidatesLarge(ctx, fieldKey, fieldDrivenWhere, itemArgs, 2001)
			if err != nil {
				return FacetCollectionsPage{}, err
			}
			if orderByName {
				sort.SliceStable(cands, func(i, j int) bool {
					if !facetNameLess(cands[i].label, cands[j].label) && !facetNameLess(cands[j].label, cands[i].label) {
						return cands[i].pid < cands[j].pid
					}
					return facetNameLess(cands[i].label, cands[j].label)
				})
			} else {
				sort.SliceStable(cands, func(i, j int) bool {
					if cands[i].count != cands[j].count {
						return cands[i].count > cands[j].count
					}
					return facetNameLess(cands[i].label, cands[j].label)
				})
			}
			if offset < len(cands) {
				end := min(offset+limit, len(cands))
				for _, c := range cands[offset:end] {
					pageBuckets = append(pageBuckets, FacetBucket{ID: c.label, Label: c.label, Count: c.count})
					pagePersonIDs = append(pagePersonIDs, c.pid)
				}
				more = end < len(cands)
			}
			break
		}
		orderClause := `cnt DESC, LOWER(MIN(f.v_text)) ASC, MIN(f.v_text) ASC, f.v_int ASC`
		if orderByName {
			orderClause = `LOWER(MIN(f.v_text)) ASC, MIN(f.v_text) ASC, f.v_int ASC`
		}
		var rows *sql.Rows
		if len(terms) > 0 {
			var subWhere strings.Builder
			var subArgs []any
			if isPG {
				subWhere.WriteString(`f.field = ? AND f.v_int > 0 AND f.v_text <> ''`)
			} else {
				subWhere.WriteString(`f.field = ? AND f.v_int + 0 > 0 AND f.v_text <> ''`)
			}
			subArgs = append(subArgs, fieldKey)
			appendFoldedWordPrefixDialect(&subWhere, &subArgs, isPG, terms)
			subArgs = append(subArgs, 50000)
			qArgs := append(subArgs, itemArgs...)
			qArgs = append(qArgs, limit+1, offset)
			rows, err = s.catalogueReader(ctx).QueryContext(ctx,
				`SELECT f.v_int, MIN(f.v_text) AS label, COUNT(*) AS cnt
				 FROM (SELECT item_ref, v_int, v_text FROM plugin_item_fields f WHERE `+subWhere.String()+` LIMIT ?) f
				 JOIN plugin_items i ON i.item_ref = f.item_ref
				 WHERE `+fieldDrivenWhere+`
				 GROUP BY f.v_int
				 ORDER BY `+orderClause+`
				 LIMIT ? OFFSET ?`, qArgs...)
		} else {
			qArgs := append(append([]any(nil), itemArgs...), fieldKey, limit+1, offset)
			rows, err = s.catalogueReader(ctx).QueryContext(ctx,
				`SELECT f.v_int, MIN(f.v_text) AS label, COUNT(*) AS cnt
				 FROM plugin_item_fields f
				 JOIN plugin_items i ON i.item_ref = f.item_ref
				 WHERE `+itemWhere+` AND f.field = ? AND f.v_int <> 0 AND f.v_int > 0 AND f.v_text <> ''
				 GROUP BY f.v_int
				 ORDER BY `+orderClause+`
				 LIMIT ? OFFSET ?`, qArgs...)
		}
		if err != nil {
			return FacetCollectionsPage{}, err
		}
		for rows.Next() {
			var pid int64
			var label string
			var cnt int
			if err := rows.Scan(&pid, &label, &cnt); err != nil {
				rows.Close()
				return FacetCollectionsPage{}, err
			}
			label = strings.TrimSpace(label)
			if label != "" && cnt > 0 {
				pageBuckets = append(pageBuckets, FacetBucket{ID: label, Label: label, Count: cnt})
				pagePersonIDs = append(pagePersonIDs, pid)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return FacetCollectionsPage{}, err
		}
		rows.Close()
		if len(pageBuckets) > limit {
			pageBuckets = pageBuckets[:limit]
			pagePersonIDs = pagePersonIDs[:limit]
			more = true
		}

	case !isEnv && !isDateDecade && (fieldType == "string" || fieldType == "strings" || fieldType == "enum" || fieldType == "bool"):
		if q.Policy.Passive() && libTally.active {
			if libTally.countFor(targetLevel) == 0 {
				break
			}
			var tallyWhere strings.Builder
			tallyWhere.WriteString(`library_id = ? AND level = ? AND field = ?`)
			tallyArgs := []any{int64(q.LibraryID), targetLevel, fieldKey}
			tallyWhere.WriteString(facetPickerPredicate("v_text", pickerValues, &tallyArgs))
			appendFoldedWordPrefixCol(&tallyWhere, &tallyArgs, "v_fold", terms)
			orderClause := `cnt DESC, v_lower ASC, v_text ASC`
			if isPG {
				orderClause = `cnt DESC, left(v_lower, 256) ASC, v_lower ASC, v_text ASC`
			}
			if orderByName {
				orderClause = `v_lower ASC, v_text ASC`
				if isPG {
					orderClause = `left(v_lower, 256) ASC, v_lower ASC, v_text ASC`
				}
			}
			tallyArgs = append(tallyArgs, limit+1, offset)
			rows, err := s.catalogueReader(ctx).QueryContext(ctx,
				`SELECT v_text, cnt, rep_ref
				 FROM plugin_item_field_tally
				 WHERE `+tallyWhere.String()+`
				 ORDER BY `+orderClause+`
				 LIMIT ? OFFSET ?`, tallyArgs...)
			if err != nil {
				return FacetCollectionsPage{}, err
			}
			for rows.Next() {
				var val, repRef string
				var cnt int
				if err := rows.Scan(&val, &cnt, &repRef); err != nil {
					rows.Close()
					return FacetCollectionsPage{}, err
				}
				if val != "" && cnt > 0 {
					pageBuckets = append(pageBuckets, FacetBucket{ID: val, Label: val, Count: cnt})
					pageRepRefs = append(pageRepRefs, repRef)
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return FacetCollectionsPage{}, err
			}
			rows.Close()
			if len(pageBuckets) > limit {
				pageBuckets = pageBuckets[:limit]
				pageRepRefs = pageRepRefs[:limit]
				more = true
			}
			break
		}
		if !smallLib && len(terms) == 0 {
			raw, err := s.scanFieldTextCountsLarge(ctx, fieldKey, fieldDrivenWhere, itemArgs, 2001, pickerValues...)
			if err != nil {
				return FacetCollectionsPage{}, err
			}
			if orderByName {
				sort.SliceStable(raw, func(i, j int) bool {
					return facetNameLess(raw[i].Value, raw[j].Value)
				})
			} else {
				sort.SliceStable(raw, func(i, j int) bool {
					if raw[i].Count != raw[j].Count {
						return raw[i].Count > raw[j].Count
					}
					return facetNameLess(raw[i].Value, raw[j].Value)
				})
			}
			if offset < len(raw) {
				end := min(offset+limit, len(raw))
				var refineIdxs []int
				for _, fc := range raw[offset:end] {
					idx := len(pageBuckets)
					pageBuckets = append(pageBuckets, FacetBucket{ID: fc.Value, Label: fc.Value, Count: fc.Count})
					if fc.Count >= 2001 {
						refineIdxs = append(refineIdxs, idx)
					}
				}
				if len(refineIdxs) > 0 {
					arms := make([]string, len(refineIdxs))
					rArgs := make([]any, 0, 2*len(refineIdxs)+1+len(itemArgs))
					for i, bIdx := range refineIdxs {
						if i == 0 {
							arms[i] = `SELECT CAST(? AS INTEGER) AS idx, CAST(? AS TEXT) AS val`
						} else {
							arms[i] = `SELECT ?, ?`
						}
						rArgs = append(rArgs, bIdx, pageBuckets[bIdx].ID)
					}
					rArgs = append(rArgs, fieldKey)
					rArgs = append(rArgs, itemArgs...)
					refineTextCond := `f.v_text = refine.val`
					if isPG {
						refineTextCond = `left(f.v_text, 256) = left(refine.val, 256) AND f.v_text = refine.val`
					}
					if rRows, rErr := s.catalogueReader(ctx).QueryContext(ctx, `
WITH refine(idx, val) AS (
	`+strings.Join(arms, "\n\tUNION ALL\n\t")+`
)
SELECT idx, (
	SELECT COUNT(*) FROM (
		SELECT 1 FROM plugin_item_fields f
		JOIN plugin_items i ON i.item_ref = f.item_ref
		WHERE f.field = ? AND `+refineTextCond+` AND `+fieldDrivenWhere+`
		LIMIT 25001
	) s
) FROM refine`, rArgs...); rErr == nil {
						for rRows.Next() {
							var bIdx, cnt int
							if rRows.Scan(&bIdx, &cnt) == nil && bIdx >= 0 && bIdx < len(pageBuckets) {
								pageBuckets[bIdx].Count = cnt
							}
						}
						rRows.Close()
					}
				}
				more = end < len(raw)
			}
			break
		}
		orderClause := `cnt DESC, LOWER(f.v_text) ASC, f.v_text ASC`
		if orderByName {
			orderClause = `LOWER(f.v_text) ASC, f.v_text ASC`
		}
		var rows *sql.Rows
		if len(terms) > 0 {
			var subWhere strings.Builder
			var subArgs []any
			subWhere.WriteString(`f.field = ? AND f.v_text <> ''`)
			subArgs = append(subArgs, fieldKey)
			subWhere.WriteString(facetPickerPredicate("f.v_text", pickerValues, &subArgs))
			appendFoldedWordPrefixDialect(&subWhere, &subArgs, isPG, terms)
			subArgs = append(subArgs, 50000)
			qArgs := append(subArgs, itemArgs...)
			qArgs = append(qArgs, limit+1, offset)
			rows, err = s.catalogueReader(ctx).QueryContext(ctx,
				`SELECT f.v_text, COUNT(*) AS cnt
				 FROM (SELECT item_ref, v_text FROM plugin_item_fields f WHERE `+subWhere.String()+` LIMIT ?) f
				 JOIN plugin_items i ON i.item_ref = f.item_ref
				 WHERE `+fieldDrivenWhere+`
				 GROUP BY f.v_text
				 ORDER BY `+orderClause+`
				 LIMIT ? OFFSET ?`, qArgs...)
		} else {
			qArgs := append(append([]any(nil), itemArgs...), fieldKey)
			pickerSQL := facetPickerPredicate("f.v_text", pickerValues, &qArgs)
			qArgs = append(qArgs, limit+1, offset)
			rows, err = s.catalogueReader(ctx).QueryContext(ctx,
				`SELECT f.v_text, COUNT(*) AS cnt
				 FROM plugin_item_fields f
				 JOIN plugin_items i ON i.item_ref = f.item_ref
				 WHERE `+itemWhere+` AND f.field = ? AND f.v_text <> ''`+pickerSQL+`
				 GROUP BY f.v_text
				 ORDER BY `+orderClause+`
				 LIMIT ? OFFSET ?`, qArgs...)
		}
		if err != nil {
			return FacetCollectionsPage{}, err
		}
		for rows.Next() {
			var val string
			var cnt int
			if err := rows.Scan(&val, &cnt); err != nil {
				rows.Close()
				return FacetCollectionsPage{}, err
			}
			if val != "" && cnt > 0 {
				pageBuckets = append(pageBuckets, FacetBucket{ID: val, Label: val, Count: cnt})
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return FacetCollectionsPage{}, err
		}
		rows.Close()
		if len(pageBuckets) > limit {
			pageBuckets = pageBuckets[:limit]
			more = true
		}

	default:
		all, err := s.FacetBuckets(ctx, q.LibraryID, q.Level, q.Policy, fieldKey)
		if err != nil {
			return FacetCollectionsPage{}, err
		}
		if len(terms) > 0 {
			filtered := all[:0]
			for _, b := range all {
				if foldedWordsMatch(b.Label, terms) || foldedWordsMatch(b.ID, terms) {
					filtered = append(filtered, b)
				}
			}
			all = filtered
		}
		if orderByName {
			sort.SliceStable(all, func(i, j int) bool {
				return facetNameLess(all[i].Label, all[j].Label)
			})
		} else {
			sort.SliceStable(all, func(i, j int) bool {
				if all[i].Count != all[j].Count {
					return all[i].Count > all[j].Count
				}
				return facetNameLess(all[i].Label, all[j].Label)
			})
		}
		if offset < len(all) {
			end := min(offset+limit, len(all))
			pageBuckets = all[offset:end]
			more = end < len(all)
		}
	}

	if len(pageBuckets) == 0 {
		return FacetCollectionsPage{Items: []FacetCollection{}}, nil
	}

	var newest []*core.KindItem
	if len(pageRepRefs) == len(pageBuckets) {
		byRef, err := s.resolveItemsByRefs(ctx, pageRepRefs, true)
		if err != nil {
			return FacetCollectionsPage{}, err
		}
		newest = make([]*core.KindItem, len(pageBuckets))
		var missingIdxs []int
		for i, ref := range pageRepRefs {
			if it, ok := byRef[ref]; ok {
				cp := it
				newest[i] = &cp
			} else {
				missingIdxs = append(missingIdxs, i)
			}
		}
		if len(missingIdxs) > 0 {
			missBuckets := make([]FacetBucket, len(missingIdxs))
			var missPIDs []int64
			for j, idx := range missingIdxs {
				missBuckets[j] = pageBuckets[idx]
				if len(pagePersonIDs) == len(pageBuckets) {
					missPIDs = append(missPIDs, pagePersonIDs[idx])
				}
			}
			var filled []*core.KindItem
			if !isEnv && !isDateDecade && fieldType == "people" {
				filled, err = s.resolveNewestByPersonIDs(ctx, q.LibraryID, fieldKey, missPIDs, missBuckets, fieldDrivenWhere, itemArgs, libTally, targetLevel, q.Policy.Passive())
			} else {
				filled, err = s.resolveNewestByTextBuckets(ctx, q.LibraryID, fieldKey, missBuckets, fieldDrivenWhere, itemArgs, libTally, targetLevel, q.Policy.Passive())
			}
			if err != nil {
				return FacetCollectionsPage{}, err
			}
			for j, idx := range missingIdxs {
				if j < len(filled) && filled[j] != nil {
					newest[idx] = filled[j]
				}
			}
		}
	} else {
		switch {
		case !isEnv && !isDateDecade && fieldType == "people":
			newest, err = s.resolveNewestByPersonIDs(ctx, q.LibraryID, fieldKey, pagePersonIDs, pageBuckets, fieldDrivenWhere, itemArgs, libTally, targetLevel, q.Policy.Passive())
		case !isEnv && !isDateDecade && (fieldType == "string" || fieldType == "strings" || fieldType == "enum" || fieldType == "bool"):
			newest, err = s.resolveNewestByTextBuckets(ctx, q.LibraryID, fieldKey, pageBuckets, fieldDrivenWhere, itemArgs, libTally, targetLevel, q.Policy.Passive())
		case !isEnv && !isDateDecade && fieldType == "int":
			newest, err = s.resolveNewestByIntBuckets(ctx, fieldKey, pageBuckets, fieldDrivenWhere, itemArgs)
		case !isEnv && !isDateDecade && fieldType == "float":
			newest, err = s.resolveNewestByFloatBuckets(ctx, fieldKey, pageBuckets, fieldDrivenWhere, itemArgs)
		default:
			newest, err = s.resolveNewestByPredicateBuckets(ctx, fieldKey, fieldTypes, pageBuckets, itemWhere, itemArgs)
		}
		if err != nil {
			return FacetCollectionsPage{}, err
		}
	}

	out := make([]FacetCollection, len(pageBuckets))
	for i, b := range pageBuckets {
		out[i] = FacetCollection{
			ID:    b.ID,
			Label: b.Label,
			Count: b.Count,
		}
		if i < len(newest) && newest[i] != nil {
			out[i].NewestItem = newest[i]
		}
	}
	return FacetCollectionsPage{Items: out, More: more}, nil
}

func browseOffset(offsets []int) int {
	if len(offsets) == 0 {
		return 0
	}
	return offsets[0]
}
