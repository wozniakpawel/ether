package pluginitems

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// StoredPeopleSearchRanks resolves bounded person names, then uses their
// indexed credit fields as an additional rank source. It reads no item
// payload until the shared search page selects a key.
func (s *Service) StoredPeopleSearchRanks(ctx context.Context, q SearchQuery, policy TitleRankPolicy, resumable, global bool, partial, exact float64) (core.StoredPluginSearchRank, error) {
	policy.TitleGenresIndexed, policy.GenresUnknown = s.titleGenresIndexed(ctx), s.genresUnknownIn(ctx, policy.Decl.Key)
	fields := declaredPeopleFields(policy.Decl)
	tokens := tokenizeSearchQuery(q.Query)
	if len(fields) == 0 || len(tokens) == 0 {
		return core.StoredPluginSearchRank{}, nil
	}
	people, err := s.searchPeopleCandidates(ctx, q.LibraryID, q.Policy, q.Query, tokens, fields, 20)
	if err != nil || len(people) == 0 {
		return core.StoredPluginSearchRank{}, err
	}
	dialect := store.DialectOf(s.db)
	pg := dialect == store.Postgres
	view := BrowseQuery{LibraryID: q.LibraryID, Policy: q.Policy, TabPolicy: q.TabPolicy, ViewerID: q.ViewerID,
		Levels: q.Levels, AnyLevel: true, Watched: q.Watched, PersonID: q.PersonID, ExcludeKeys: q.ExcludeKeys, Facets: q.Facets, ExcludeFacets: q.ExcludeFacets}
	view.seek = true
	plan, err := s.buildBrowsePlan(ctx, view, "", "", "sort_title", "str", false, false, 1, browseTallyInfo{})
	if err != nil || plan.empty {
		return core.StoredPluginSearchRank{}, err
	}
	key := pluginRatingKeySQL("i.seq")
	popularity := "CAST(COALESCE(" + positiveRankField(pg, []string{"popularity", "fans", "listeners"}, false) + ",0) AS DOUBLE PRECISION)"
	predicate, bind := policy.predicate(dialect, key, popularity, positiveRankField(pg, policy.DurationFields(), true))
	if predicate == "0=1" {
		return core.StoredPluginSearchRank{}, nil
	}
	where, viewArgs := plan.fullWhereAndArgs()
	where += " AND (" + predicate + ")"
	viewArgs = append(append([]any(nil), viewArgs...), bind...)
	if resumable {
		where += " AND EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=" + key + " AND w.view_offset_ns>0)"
		viewArgs = append(viewArgs, plan.viewerID)
	}
	match := strings.Join(core.FoldSearchWords(q.Query), " ")
	var arms []string
	var args []any
	for _, person := range people {
		if !core.IsPluginPersonID(person.id) {
			continue
		}
		score := partial
		if strings.Join(core.FoldSearchWords(person.name), " ") == match {
			score = exact
		}
		if global {
			score *= 0.82
		}
		arms = append(arms, "SELECT * FROM (SELECT "+key+" AS key,CAST(0 AS INTEGER) AS name_rank,"+
			"CAST(? AS DOUBLE PRECISION) AS score,"+popularity+" AS popularity FROM plugin_items i WHERE "+where+
			" AND i.item_ref IN (SELECT f.item_ref FROM plugin_item_fields f WHERE f.v_int=? AND f.field IN ("+
			store.Placeholders(len(fields))+`)) ORDER BY i.released DESC,i.year DESC,i.sort_title,i.item_ref LIMIT 500) person_items`)
		args = append(args, score)
		args = append(args, viewArgs...)
		args = append(args, person.id)
		for _, field := range fields {
			args = append(args, field)
		}
	}
	if len(arms) == 0 {
		return core.StoredPluginSearchRank{}, nil
	}
	return core.StoredPluginSearchRank{
		SQL: "SELECT key,MAX(name_rank) AS name_rank,MAX(score) AS score,MAX(popularity) AS popularity FROM (" +
			strings.Join(arms, " UNION ALL ") + ") people GROUP BY key",
		Args: args,
	}, nil
}
