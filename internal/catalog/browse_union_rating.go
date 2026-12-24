package catalog

import (
	"context"
	"reflect"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (c *Catalog) planTitleUnionRating(ctx context.Context, q core.BrowseQuery, plan *titleUnionPlan, scopes []titleUnionCountScope, filters []core.Filter, person int64, countIndex string) {
	if person != 0 {
		return // Keep credit-driven membership and rank together.
	}
	for i := range scopes {
		f := &scopes[i].filter
		if len(f.ExtraRules) == 0 && f.ExtraFallback == "show" {
			f.ExtraFallback = "" // The predicate compiler omits this passive policy.
		}
	}

	// A sparse filter can be cheaper to drive from its own membership index.
	// Walk the live rating indexes only for filters suited to an ordered walk.
	walk := true
	for _, scope := range scopes {
		f := scope.filter
		f.ManualLibraryID = 0 // Manual assignment is a predicate on the row itself.
		// Step Aside checks the current title by key, like the release gate.
		f.StepAsideProtocol, f.StepAsideRevision, f.StepAsideSessionKeys = "", 0, nil
		// Check source selectivity per type below. The compiled predicate
		// retains every source arm, including its visibility rules.
		f.CatalogueSources = nil
		if !walkableFilter(f) || f.IncludeKeys != nil {
			walk = false
			break
		}
	}
	var ranks []titleUnionSource
	var tallies []titleUnionCountScope
	allTallies := true
	var countParts []string
	var countArgs []any
	const from = " FROM catalog_titles t"
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		var typeScopes []titleUnionCountScope
		var predicates []string
		var args []any
		var hasSources, hasBroadSource bool
		for _, scope := range scopes {
			if scope.filter.Type == "" || scope.filter.Type == typ {
				typeScopes = append(typeScopes, scope)
				predicates = append(predicates, "("+scope.where+")")
				args = append(args, scope.args...)
				hasSources = hasSources || len(scope.filter.CatalogueSources) > 0
				hasBroadSource = hasBroadSource || !hasRestrictedCatalogueSources(scope.filter.CatalogueSources)
			}
		}
		if len(typeScopes) == 0 {
			continue
		}
		// Every native browse arm excludes adults. Keep both index prefix
		// columns outside the OR. Multiple libraries of the same type still
		// share one predicate and cannot yield a key twice.
		prefix := "t.type='" + string(typ) + "' AND t.adult=0 AND "
		predicate := strings.Join(predicates, " OR ")
		bounds, args, _ := sharedTitleUnionBounds("", args, filters)
		where := prefix + "(" + predicate + ")" + bounds
		if tally, ok := ratingUnionTallyScope(typ, typeScopes, where, args); ok {
			tallies = append(tallies, tally)
		} else {
			allTallies = false
		}
		// A type admitted only by restricted sources can still be cheaper
		// to drive from its membership index, even if another type is broad.
		walk = walk && hasBroadSource
		if !walk {
			continue
		}
		if hasSources || store.DialectOf(c.db) == store.SQLite {
			// Evaluate the whole source union on each candidate. An exposed OR
			// lets PostgreSQL build bitmaps of the broad release and rule arms
			// before it can return any rows to the rank or count limit. SQLite
			// loses the order of the index over it and asks every title without a
			// rating, half a library, for one page.
			where = prefix + "CASE WHEN " + predicate + " THEN TRUE ELSE FALSE END" + bounds
		}
		ranks = append(ranks, c.catalogueRatingRanks(q, typ, from, where, args)...)
		if countIndex == "" {
			// Apply the existing cap to each planner input, then to the union.
			// A mixed-type OR can choose a plan that scans before the cap.
			countParts = append(countParts, "SELECT 1 FROM (SELECT 1"+from+" WHERE "+where+" LIMIT ?) type_matches")
			countArgs = append(countArgs, args...)
			countArgs = append(countArgs, itemTotalCap+1)
		}
	}
	plan.nativeCounts = nil
	// An active pin can admit an older row outside the tally's exceptions.
	if allTallies && len(tallies) > 0 &&
		(c.playbackPins.Load() == nil || len(c.pinSnapshot(ctx).keys) == 0) {
		plan.nativeCounts = tallies
	}
	if !walk {
		return
	}
	plan.nativeRanks = ranks
	if len(countParts) > 1 {
		plan.boundedNativeCountSQL = "SELECT COUNT(*) FROM (" + strings.Join(countParts, " UNION ALL ") + " LIMIT ?) matches"
		plan.boundedNativeCountArgs = append(countArgs, itemTotalCap+1)
	}
}

func ratingUnionTallyScope(typ core.MediaType, scopes []titleUnionCountScope, where string, args []any) (titleUnionCountScope, bool) {
	first := scopes[0].filter
	if first.Type != typ {
		return titleUnionCountScope{}, false
	}
	if len(scopes) == 1 {
		return titleUnionCountScope{first, where, args}, true
	}
	base := first
	base.ManualLibraryID = 0
	// Only the manual-library restriction may differ. Any other difference
	// may change membership beyond the tally's known exceptions.
	if len(base.CatalogueSources) != 0 || base.Group != nil || len(base.ExtraRules) != 0 {
		return titleUnionCountScope{}, false
	}
	for _, scope := range scopes[1:] {
		f := scope.filter
		f.ManualLibraryID = 0
		if !reflect.DeepEqual(f, base) {
			return titleUnionCountScope{}, false
		}
	}
	// tallyTotal rechecks the union predicate for manual titles outside the
	// first library. Inside it, the first arm already admits every title
	// matching the common predicate, so those rows need no extra correction.
	return titleUnionCountScope{first, where, args}, true
}

func (c *Catalog) catalogueRatingRanks(q core.BrowseQuery, typ core.MediaType, from, where string, args []any) []titleUnionSource {
	// These ranks read the plain rating, so they walk its index.
	from += c.indexedBy(plexClientCoverName("rating", q.Desc)) + " WHERE " + where
	direction := " ASC"
	if q.Desc {
		direction = " DESC"
	}
	var ranks []titleUnionSource
	for _, op := range []string{">", "<", "="} {
		value, order := "t.rating", " ORDER BY t.rating"+direction+", t.key ASC"
		if op == "=" {
			// rating is stored NOT NULL. Zero is the only native NULL sort
			// value; the equality range is already in ascending key order.
			value, order = "NULLIF(t.rating,0)", " ORDER BY t.key ASC"
		}
		// Raw nonzero ratings match (type, adult, rating, key). Split the
		// two ranges so walking either direction never crosses the zeros.
		ranks = append(ranks, titleUnionSource{
			TitleBrowseRank: core.TitleBrowseRank{
				SQL:  "SELECT t.key AS rating_key, " + value + " AS sort_value, t.sort_title" + from + " AND t.rating" + op + "0",
				Args: args,
			},
			order: order, typ: typ,
		})
	}
	return ranks
}
