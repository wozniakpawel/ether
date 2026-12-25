package pluginitems

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// StoredCollectionSearchRanks keeps picked part keys and uses the same
// collection postings and browse predicates as SearchCollectionPage.
func (s *Service) StoredCollectionSearchRanks(ctx context.Context, query string, q BrowseQuery, policy TitleRankPolicy, resumable bool) (core.StoredPluginSearchRank, error) {
	policy.TitleGenresIndexed, policy.GenresUnknown = s.titleGenresIndexed(ctx), s.genresUnknownIn(ctx, policy.Decl.Key)
	tokens := tokenizeSearchQuery(query)
	if len(tokens) == 0 || q.CollectionID <= 0 {
		return core.StoredPluginSearchRank{}, nil
	}
	dialect := store.DialectOf(s.db)
	pg := dialect == store.Postgres
	collectionSearchTokens(tokens, pg)
	q.seek = true
	plan, err := s.buildBrowsePlan(ctx, q, "", q.Level, "sort_title", "str", false, false, 1, browseTallyInfo{})
	if err != nil || plan.empty {
		return core.StoredPluginSearchRank{}, err
	}
	const key = "r.rating_key"
	popularity := "CAST(COALESCE(" + positiveRankField(pg, []string{"popularity", "fans", "listeners"}, false) + ",0) AS DOUBLE PRECISION)"
	predicate, bind := policy.predicate(dialect, key, popularity, positiveRankField(pg, policy.DurationFields(), true))
	if predicate == "0=1" {
		return core.StoredPluginSearchRank{}, nil
	}
	var where strings.Builder
	where.WriteString("p.collection_id=? AND p.library_id=? AND p.term=? AND r.live=1 AND r.rating_key>0 AND ")
	where.WriteString(plan.baseWhere)
	args := append([]any{q.CollectionID, int64(q.LibraryID), tokens[0]}, plan.baseArgs...)
	for _, term := range tokens[1:] {
		where.WriteString(` AND EXISTS (SELECT 1 FROM plugin_collection_terms w
			WHERE w.collection_id=p.collection_id AND w.library_id=p.library_id AND w.item_ref=p.item_ref AND w.term=?)`)
		args = append(args, term)
	}
	where.WriteString(" AND (" + predicate + ")")
	args = append(args, bind...)
	if resumable {
		where.WriteString(" AND EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=" + key + " AND w.view_offset_ns>0)")
		args = append(args, plan.viewerID)
	}
	from := `plugin_collection_terms p JOIN plugin_collection_items r ON r.collection_id=p.collection_id AND r.item_ref=p.item_ref`
	from = collectionEntryJoin(pg, from)
	title := "CASE WHEN r.part_key=0 THEN i.title ELSE r.part_title END"
	if pg {
		candidates := "SELECT " + key + " AS key," + title + " AS title,r.sort_title,r.item_ref AS member_ref,i.year," + popularity +
			" AS popularity FROM " + from + " WHERE " + where.String()
		rank := postgresStoredSearchRanks(SearchQuery{Query: query, CollectionID: q.CollectionID}, candidates, args, false)
		// Collection cards have no plugin title score. Their title order
		// is explicit, including the stable tie-break among picked parts.
		rank.SQL = `SELECT key,name_rank,0.0 AS score,popularity,sort_title,member_ref FROM (` + rank.SQL + `) collection_ranks`
		rank.TitleOrder = true
		return rank, nil
	}
	return core.StoredPluginSearchRank{
		SQL: "SELECT " + key + " AS key,ether_search_name_rank(?," + title + ",i.year) AS name_rank,0.0 AS score," +
			popularity + " AS popularity,r.sort_title,r.item_ref AS member_ref FROM " + from + " WHERE " + where.String(),
		Args: append([]any{query}, args...), TitleOrder: true,
	}, nil
}

func (s *Service) StoredSearchCollectionItems(ctx context.Context, collectionID int64, libraryID core.LibraryID, keys []core.RatingKey) ([]core.KindItem, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	pg := store.DialectOf(s.db) == store.Postgres
	requested := "SELECT value FROM json_each(?)"
	if pg {
		requested = "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))"
	}
	where, args := collectionPredicate(collectionID, libraryID)
	return s.queryItems(ctx, "SELECT "+collectionProjectedCols(prefixedItemCols("i."))+" FROM "+collectionIndexSource(pg, "")+
		" WHERE "+where+" AND r.rating_key IN ("+requested+")", append(args, string(raw)), true)
}
