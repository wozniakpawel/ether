package catalog

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// readRankedRoots applies the raw catalogue release and published availability
// predicates before the page cut. Only keys and ranking inputs enter the
// selection query; catalogue display rows are read from its selected keys. The
// score alone decides: an exact name is in it, and so is how well known a title is.
func (c *Catalog) readRankedRoots(ctx context.Context, keys []core.RatingKey, scores map[core.RatingKey]float64, limit int) ([]core.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	type hit struct {
		Key   core.RatingKey `json:"key"`
		Score float64        `json:"score"`
	}
	doneAffinity := core.MeasureSearch(ctx, "affinity")
	var known map[core.RatingKey]int
	if affinity := core.SearchAffinity(ctx); affinity != nil {
		known = affinity(ctx, keys)
	}
	doneAffinity()
	input := make([]hit, len(keys))
	for i, key := range keys {
		input[i] = hit{
			Key: key, Score: searchScoreWithAffinity(scores[key], known[key]),
		}
	}
	data, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	source := `SELECT json_extract(value,'$.key') AS key,json_extract(value,'$.score') AS score FROM json_each(?)`
	if store.DialectOf(c.db) == store.Postgres {
		source = `SELECT CAST(value->>'key' AS BIGINT) AS key,CAST(value->>'score' AS DOUBLE PRECISION) AS score
			FROM json_array_elements(CAST(? AS JSON))`
	}
	cols := qualifiedTitleCols("t")
	memoRatings := reqmemo.Active(ctx)
	if memoRatings {
		cols += ", " + storedEnforcementSQL("t")
	}
	gate, gateArgs := c.searchGateConds(ctx, "t")
	release, releaseArgs := c.searchRootReleaseSQL("t")
	where := `t.adult=0 AND ` + searchWithoutAlias("t.key") + " AND " + release
	if gate != "" {
		where += " AND " + gate
	}
	args := append(append([]any{string(data)}, releaseArgs...), gateArgs...)
	args = append(args, limit)
	gen := c.writeGen.Load()
	titles, err := c.querySearchRows(ctx, false, true,
		memoRatings, `WITH page AS MATERIALIZED (
			SELECT t.canonical_key, ranked.score, t.popularity FROM (`+source+`) ranked
			JOIN catalog_search_titles t ON t.canonical_key=ranked.key WHERE `+where+`
			ORDER BY ranked.score DESC,t.popularity DESC,t.canonical_key LIMIT ?
		)
		SELECT `+cols+` FROM page JOIN catalog_titles t ON t.key=page.canonical_key
		ORDER BY page.score DESC,page.popularity DESC,page.canonical_key`, args...)
	if err != nil {
		return nil, err
	}
	c.rememberSearchShowEvidence(ctx, gen, titles)
	for i := range titles {
		key := titles[i].Key
		titles[i].SearchScore = searchScoreWithAffinity(scores[key], known[key])
	}
	return titles, nil
}

// searchRootReleaseSQL matches the raw release check used before hydration.
func (c *Catalog) searchRootReleaseSQL(alias string) (string, []any) {
	sql := `(((t.released_ts<>0 OR t.release_epoch=1) AND (t.released_ts<=? OR (t.type='movie' AND ?<>0)))
		OR (t.released_ts=0 AND t.release_epoch<>1 AND t.manual_type<>''))`
	return strings.ReplaceAll(sql, "t.", alias+"."), []any{c.now().Unix(), flagInt(c.config().ShowUpcomingMovies)}
}
