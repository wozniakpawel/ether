package pluginitems

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"
	"unicode"

	"modernc.org/sqlite"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_plugin_container_name", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		value, _ := args[0].(string)
		return SearchContainerName(value), nil
	})
}

// SearchContainerName matches a container named by the query, independent
// of case, punctuation, spacing and a leading article.
func SearchContainerName(value string) string {
	var name strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			name.WriteRune(r)
		case r == '&':
			name.WriteString("and")
		}
	}
	return strings.TrimPrefix(name.String(), "the")
}

// StoredContainerSearchRanks projects the same bounded group of direct
// children that the live title search gives an exact named container.
func (s *Service) StoredContainerSearchRanks(ctx context.Context, q SearchQuery, policy TitleRankPolicy,
	titles core.StoredPluginSearchRank, levels []string, resumable bool,
) (core.StoredPluginSearchRank, error) {
	policy.TitleGenresIndexed, policy.GenresUnknown = s.titleGenresIndexed(ctx), s.genresUnknownIn(ctx, policy.Decl.Key)
	wanted := SearchContainerName(q.Query)
	if len(levels) == 0 || titles.SQL == "" || wanted == "" {
		return core.StoredPluginSearchRank{}, nil
	}
	dialect := store.DialectOf(s.db)
	pg := dialect == store.Postgres
	view := BrowseQuery{LibraryID: q.LibraryID, Policy: q.Policy, TabPolicy: q.TabPolicy, ViewerID: q.ViewerID,
		Levels: q.Levels, AnyLevel: true, Watched: q.Watched, PersonID: q.PersonID, ExcludeKeys: q.ExcludeKeys, Facets: q.Facets, ExcludeFacets: q.ExcludeFacets}
	view.seek = true
	plan, err := s.buildBrowsePlan(ctx, view, "", "", "idx", "int", false, false, 1, browseTallyInfo{})
	if err != nil || plan.empty {
		return core.StoredPluginSearchRank{}, err
	}
	key := pluginRatingKeySQL("i.seq")
	popularity := "CAST(COALESCE(" + positiveRankField(pg, []string{"popularity", "fans", "listeners"}, false) + ",0) AS DOUBLE PRECISION)"
	predicate, values := policy.predicate(dialect, key, popularity, positiveRankField(pg, policy.DurationFields(), true))
	if predicate == "0=1" {
		return core.StoredPluginSearchRank{}, nil
	}
	where, bind := plan.fullWhereAndArgs()
	where += " AND (" + predicate + ")"
	bind = append(append([]any(nil), bind...), values...)
	if resumable {
		where += " AND EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=" + key + " AND w.view_offset_ns>0)"
		bind = append(bind, plan.viewerID)
	}
	name := "ether_plugin_container_name(parent.title)"
	nameArgs := []any{wanted}
	if pg {
		name = `regexp_replace(regexp_replace(replace(ether_search_lower(parent.title),'&','and') COLLATE "C",?,'','g'),'^the','')`
		nameArgs = []any{pluginNameWordBreaks, wanted}
	}
	args := append([]any(nil), titles.Args...)
	for _, level := range levels {
		args = append(args, level)
	}
	args = append(args, nameArgs...)
	args = append(args, bind...)
	query := `WITH named AS (
		SELECT parent.item_ref,r.score FROM (` + titles.SQL + `) r JOIN plugin_items parent ON parent.seq=r.key-` +
		fmt.Sprint(core.PluginKeyOffset) + `
		WHERE parent.level IN (` + store.Placeholders(len(levels)) + `) AND ` + name + `=?
		ORDER BY r.name_rank DESC,r.score DESC,r.popularity DESC,r.key LIMIT 1
	)
	SELECT ` + key + ` AS key,CAST(0 AS INTEGER) AS name_rank,named.score*0.98 AS score,` + popularity + ` AS popularity
	FROM named JOIN plugin_items i ON i.parent_ref=named.item_ref WHERE ` + where + `
	ORDER BY i.idx,i.sort_title,i.item_ref LIMIT 200`
	return core.StoredPluginSearchRank{SQL: query, Args: args}, nil
}

func MergeStoredPluginSearchRanks(sources ...core.StoredPluginSearchRank) core.StoredPluginSearchRank {
	var arms []string
	var args []any
	var only core.StoredPluginSearchRank
	for _, source := range sources {
		if source.SQL != "" {
			only = source
			arms = append(arms, "SELECT key,name_rank,score,popularity FROM ("+source.SQL+") source")
			args = append(args, source.Args...)
		}
	}
	if len(arms) < 2 {
		return only
	}
	return core.StoredPluginSearchRank{
		SQL: "SELECT key,MAX(name_rank) AS name_rank,MAX(score) AS score,MAX(popularity) AS popularity FROM (" +
			strings.Join(arms, " UNION ALL ") + ") matches GROUP BY key",
		Args: args,
	}
}
