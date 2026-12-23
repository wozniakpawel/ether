package catalog

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// storedCandidateWindow is how many postings a page reads from each ordered
// list before it asks which of them the viewer may see.
const storedCandidateWindow = 128

// admittedPostingRanks is the rank source of a page over arms: the rows
// readAdmittedPostingRanks finds, or renderRankedPostingRanks' own statement
// when those may not fill the page. That statement walks on until it has
// enough admitted titles, which suits a viewer who may see few of them.
func (c *Catalog) admittedPostingRanks(ctx context.Context, arms []storedPostingArm, visible string, visibleArgs []any, prefix int) (storedLexemeRankSource, error) {
	keys, complete, err := c.readAdmittedPostingRanks(ctx, arms, visible, visibleArgs, prefix)
	if err != nil {
		return storedLexemeRankSource{}, err
	}
	if !complete {
		return c.renderRankedPostingRanks(arms, visible, visibleArgs, prefix, false, false), nil
	}
	return c.searchKeyRanks(keys), nil
}

// readAdmittedPostingRanks returns the rows renderRankedPostingRanks would
// for a page: each arm's first prefix admitted titles, in (score DESC, key)
// order, with a title's best evidence over the arms. That statement writes
// the admission rule once for every list it walks. This one reads the best
// candidates of every list first and applies the rule once to their distinct
// keys, so it is a fraction of the length and is prepared that much sooner.
//
// Titles the viewer may not see take up places among the candidates. A list
// that was cut before it gave prefix admitted titles could hold more. The
// rows are then not complete, and complete is false.
func (c *Catalog) readAdmittedPostingRanks(ctx context.Context, arms []storedPostingArm, visible string, visibleArgs []any, prefix int) (keys []core.TitleSearchKey, complete bool, err error) {
	db := c.metadataReader(ctx)
	window := max(storedCandidateWindow, prefix)
	hits, args := c.renderPostingCandidates(arms, prefix, window)
	if hits == "" {
		return nil, true, nil
	}
	query := `WITH hits AS MATERIALIZED (` + hits + `), admitted AS MATERIALIZED (
			SELECT t.key FROM (SELECT DISTINCT key FROM hits) candidate CROSS JOIN catalog_titles t ON t.key=candidate.key WHERE ` + visible + `
		), cut AS (
			SELECT h.list FROM hits h LEFT JOIN admitted a ON a.key=h.key WHERE h.list>0
			GROUP BY h.list HAVING COUNT(*)>=? AND COUNT(a.key)<?
		), picked AS (
			SELECT key,name_rank,score,ROW_NUMBER() OVER (PARTITION BY arm ORDER BY score DESC,key) AS pick
			FROM (SELECT DISTINCT arm,key,name_rank,score FROM hits WHERE key IN (SELECT key FROM admitted))
		)
		SELECT 0 AS key,COUNT(*) AS name_rank,0.0 AS score FROM cut
		UNION ALL SELECT * FROM (SELECT key,MAX(name_rank),MAX(score) FROM picked WHERE pick<=? GROUP BY key)`
	args = append(args, visibleArgs...)
	args = append(args, window, prefix, prefix)
	keys, cut, err := scanAdmittedPostingRanks(ctx, db, store.PlanOnce(db, query), args)
	return keys, cut == 0, err
}

func scanAdmittedPostingRanks(ctx context.Context, db store.Querier, query string, args []any) ([]core.TitleSearchKey, int64, error) {
	rows, err := store.QueryRead(ctx, db, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []core.TitleSearchKey
	var cut int64
	for rows.Next() {
		var key, rank int64
		var score float64
		if err := rows.Scan(&key, &rank, &score); err != nil {
			return nil, 0, err
		}
		if key == 0 {
			cut = rank
			continue
		}
		out = append(out, core.TitleSearchKey{Key: core.RatingKey(key), NameRank: core.TitleNameRank(rank), Score: score})
	}
	return out, cut, rows.Err()
}

// renderPostingCandidates renders the lists renderRankedPostingRanks reads
// for a page, without its admission rule. A list that is read whole is list
// 0; one walked in rank order for window postings has a number of its own.
func (c *Catalog) renderPostingCandidates(arms []storedPostingArm, prefix, window int) (string, []any) {
	var chunks []string
	var args []any
	ordered := c.orderedJoin()
	list, read := 0, max(storedPostingCompleteRead, prefix)
	for i, arm := range arms {
		name := fmt.Sprint(arm.nameRank)
		rank, key, kind, join := "p.impact", "p.key", "p.kind", ""
		if arm.franchise {
			rank, key, kind = searchImpactRank("t"), "t.key", "t.type"
			join = ordered + "catalog_titles t ON t.collection_id=p.key"
		}
		base := strconv.Itoa(storedArmBase(arm))
		if arm.coverage {
			name = "CASE p.tier WHEN 0 THEN 2 WHEN 1 THEN 1 ELSE 0 END"
			base = "(CASE p.tier WHEN 0 THEN 1000 WHEN 1 THEN 960 WHEN 2 THEN 840 WHEN 3 THEN 720 ELSE 570 END)"
		}
		if arm.rootNames {
			name = fmt.Sprintf(storedRootName, name)
		}
		columns := func(list int) string {
			return "SELECT " + strconv.Itoa(list) + " AS list," + strconv.Itoa(i) + " AS arm," + key + " AS key," + name +
				" AS name_rank,(" + base + "+" + rank + ")/1000.0 AS score"
		}
		tail := []string{kind + " IN (" + arm.kinds + ")"}
		if arm.franchise {
			tail = append(tail, franchiseListed)
		}
		where, tailArgs := arm.filter.sql(c.substringFunc())
		if where != "" {
			tail = append(tail, where)
		}
		tailSQL := strings.Join(tail, " AND ")
		if arm.franchise {
			gram, bind := arm.gramWhere("p")
			args = append(append(args, bind...), tailArgs...)
			chunks = append(chunks, columns(0)+" FROM catalog_search_postings p"+join+" WHERE "+gram+" AND "+tailSQL)
			continue
		}
		// One bounded probe picks the branch, as in renderRankedPostingRanks.
		// A zero LIMIT keeps the other branch from reading.
		gram, bind := arm.gramWhere("c")
		branch := func(op string, limit int) (string, []any) {
			return " LIMIT CASE WHEN (SELECT COUNT(*) FROM (SELECT 1 FROM catalog_search_postings c WHERE " + gram + " LIMIT ?) AS posting_probe)" + op + "? THEN ? ELSE 0 END",
				append(slices.Clone(bind), read+1, read, limit)
		}
		limit, limitArgs := branch("<=", read)
		args = append(append(append(args, bind...), limitArgs...), tailArgs...)
		chunks = append(chunks, columns(0)+" FROM (SELECT c.gram,c.key FROM catalog_search_postings c WHERE "+gram+limit+
			") AS posting_hits"+ordered+"catalog_search_postings p ON p.gram=posting_hits.gram AND p.key=posting_hits.key WHERE "+tailSQL)
		driver := storedPostingDriver(arm)
		if driver == "" {
			continue
		}
		inRange := ""
		var rangeArgs []any
		if arm.gramEnd != "" {
			gram, bind := arm.gramWhere("x")
			inRange = " AND EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=p.key AND " + gram + " LIMIT 1 OFFSET 0)"
			rangeArgs = bind
		}
		limit, limitArgs = branch(">", window)
		for _, tier := range storedPostingTiers(driver) {
			list++
			args = append(args, driver, tier)
			args = append(append(args, rangeArgs...), tailArgs...)
			args = append(args, limitArgs...)
			chunks = append(chunks, "SELECT * FROM ("+columns(list)+" FROM catalog_search_postings p WHERE p.gram=? AND p.tier=?"+inRange+
				" AND "+tailSQL+" ORDER BY p.impact DESC,p.key"+limit+") AS tier_walk")
		}
	}
	return strings.Join(chunks, " UNION ALL "), args
}
