package catalog

import (
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Rating sorts order catalogue titles by core.WeightedRating, the
// vote-weighted (Bayesian) rating of a movie or show with votes and the plain
// rating of anything else, with 0 kept for unrated titles. The displayed
// rating stays the plain average.
//
// The value is an expression over rating, vote_count and type rather than a
// column, so the upgrade changes no row of catalog_titles. Its two indexes
// are an index-only migration, built after the server listens; until then a
// rating sort orders the same titles without them. They hold only the
// ordering columns: each indexed expression compiles into the title upsert,
// which must keep its statement cache headroom
// (TestCommitWorkQueuesKeepTitleUpsertInStmtCache), and the Plex cover
// columns would take it past that. A rating page walks the index in order
// and reads each title's row for the remaining filters.
func init() {
	const component = "catalog_rating_weighted"
	expr := weightedRatingSQL("")
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, `
CREATE INDEX catalog_titles_rating_weighted_asc ON catalog_titles(type,adult,(`+expr+`) ASC,key ASC);
CREATE INDEX catalog_titles_rating_weighted_desc ON catalog_titles(type,adult,(`+expr+`) DESC,key ASC);
`)
}

// weightedRatingIndex is the index in the order of a movie or show rating sort.
func weightedRatingIndex(desc bool) string {
	if desc {
		return "catalog_titles_rating_weighted_desc"
	}
	return "catalog_titles_rating_weighted_asc"
}

// weightedRatingSQL computes core.WeightedRating over the columns of alias
// (none when alias is empty) with the same floating-point operations, so SQL
// and in-memory rating sorts agree. Queries must use it unchanged for the
// planner to match it with the indexes above.
func weightedRatingSQL(alias string) string {
	if alias != "" {
		alias += "."
	}
	rating, votes := alias+"rating", alias+"vote_count"
	// m*C is a whole number for both priors; Go folds it exactly.
	prior := func(m, mc int) string {
		return "(" + rating + "*" + votes + "+" + strconv.Itoa(mc) + ")/(" + votes + "+" + strconv.Itoa(m) + ")"
	}
	return "CASE WHEN " + rating + "<=0 THEN 0 WHEN " + votes + "<=0 THEN " + rating +
		" WHEN " + alias + "type='movie' THEN " + prior(core.RatingPriorVotesMovie, core.RatingPriorVotesMovie*core.RatingPriorMean) +
		" WHEN " + alias + "type='show' THEN " + prior(core.RatingPriorVotesShow, core.RatingPriorVotesShow*core.RatingPriorMean) +
		" ELSE " + rating + " END"
}
