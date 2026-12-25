package catalog

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// readRankedSearchSlice selects an optional anchor or leading result after admission.
// Only the bounded live rank facts enter SQL. Display metadata stays with
// the caller, and only selected stored keys are hydrated.
func (c *Catalog) readRankedSearchSlice(ctx context.Context, queryText, scoredSQL string, args []any,
	live []rootSearchRank, order core.SearchPageOrder, anchor core.RatingKey, offset, limit int,
) (core.CanonicalSearchPage, error) {
	var page core.CanonicalSearchPage
	dialect := store.DialectOf(c.db)
	merged := "SELECT stored_scored.*,key AS item_key,CAST(-1 AS INTEGER) AS live_index,0 AS lead_position FROM stored_scored"
	if len(live) > 0 {
		input := make([][11]any, len(live))
		for i, row := range live {
			input[i] = [11]any{row.key, row.nameRank, row.popularity, row.sortNumber, row.sortSecondary,
				row.sortTitle, row.sortTitleSecondary, row.score, row.live.Key, i, row.leadPosition}
		}
		raw, err := json.Marshal(input)
		if err != nil {
			return page, err
		}
		merged += ` UNION ALL SELECT value->>0,value->>1,value->>2,value->>3,value->>4,
			value->>5,value->>6,0,value->>7,value->>8,value->>9,value->>10 FROM json_each(?)`
		if dialect == store.Postgres {
			merged = "SELECT stored_scored.*,key AS item_key,CAST(-1 AS INTEGER) AS live_index,0 AS lead_position FROM stored_scored" + `
				UNION ALL SELECT CAST(value->>0 AS BIGINT), CAST(value->>1 AS INTEGER),
				CAST(value->>2 AS DOUBLE PRECISION), CAST(value->>3 AS DOUBLE PRECISION),CAST(value->>4 AS INTEGER),
				value->>5,value->>6,CAST(0 AS BIGINT),CAST(value->>7 AS DOUBLE PRECISION),CAST(value->>8 AS BIGINT),CAST(value->>9 AS INTEGER),CAST(value->>10 AS INTEGER)
				FROM json_array_elements(CAST(? AS JSON))`
		}
		args = append(args, string(raw))
	}
	rank := "CASE WHEN lead_position=0 THEN 1 ELSE 0 END,lead_position," + rankedSearchOrderSQL(order, dialect)
	bounds := "ordinal>=anchor.at"
	if anchor == 0 {
		bounds = "1=1"
	} else if order.AdjacentTo != 0 {
		bounds = "ordinal BETWEEN anchor.at-1 AND anchor.at+1"
	}
	query := scoredSQL + `, merged AS (` + merged + `),
		picked AS (
			SELECT merged.*,ROW_NUMBER() OVER (PARTITION BY key ORDER BY ` + rank + `,live_index) AS pick FROM merged
		), ordered AS MATERIALIZED (
			SELECT picked.*,ROW_NUMBER() OVER (ORDER BY ` + rank + `) AS ordinal FROM picked WHERE pick=1
		), anchor AS (
			SELECT MIN(ordinal) AS at FROM ordered WHERE item_key=?
		), scoped AS MATERIALIZED (
			SELECT ordered.* FROM ordered CROSS JOIN anchor WHERE ` + bounds + `
		), first_other AS (
			SELECT MIN(ordinal) AS at FROM scoped WHERE name_rank=0
		), summary AS (
			SELECT COUNT(*) AS total,COUNT(CASE WHEN name_rank=? AND (first_other.at IS NULL OR ordinal<first_other.at) THEN 1 END) AS exact,
				CASE WHEN COUNT(CASE WHEN name_rank>0 OR score>=0.83 THEN 1 END)>0 THEN 1 ELSE 0 END AS named
			FROM scoped CROSS JOIN first_other
		), selected AS (
			SELECT key,name_rank,score,live_index,collection_library,ordinal FROM scoped ORDER BY ordinal LIMIT ? OFFSET ?
		)
		SELECT s.total,s.exact,s.named,p.key,p.name_rank,p.score,p.live_index,p.collection_library
		FROM summary s LEFT JOIN selected p ON 1=1 ORDER BY p.ordinal`
	db := c.metadataReader(ctx)
	rows, err := store.QueryReadWithoutJIT(ctx, db, store.PlanOnce(db, query),
		append(args, anchor, int(core.ExactTitleName), max(0, limit), max(0, offset))...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	var picked []rootSearchRank
	for rows.Next() {
		var named int
		var key, nameRank, liveIndex, collectionLibrary sql.NullInt64
		var score sql.NullFloat64
		if err := rows.Scan(&page.Total, &page.ExactTitlePrefix, &named, &key, &nameRank, &score, &liveIndex, &collectionLibrary); err != nil {
			return page, err
		}
		page.Named = named != 0
		if !key.Valid {
			continue
		}
		row := rootSearchRank{key: core.RatingKey(key.Int64), nameRank: core.TitleNameRank(nameRank.Int64), score: score.Float64, collectionLibrary: core.LibraryID(collectionLibrary.Int64)}
		if liveIndex.Int64 >= 0 {
			row.live = live[liveIndex.Int64].live
		}
		picked = append(picked, row)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if err := rows.Close(); err != nil {
		return page, err
	}
	if anchor != 0 && page.Total == 0 {
		return page, core.ErrNotFound
	}
	return c.hydrateSearchRanks(ctx, queryText, page, picked)
}
