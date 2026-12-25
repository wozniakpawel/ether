package pluginitems

import (
	"context"
	"database/sql/driver"
	"fmt"
	"math"
	"slices"
	"strings"

	"modernc.org/sqlite"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_plugin_title_score", 4, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		title, _ := args[0].(string)
		sortTitle, _ := args[1].(string)
		query, _ := args[2].(string)
		popularity, _ := args[3].(float64)
		score, _ := TitleSearchScore(title, sortTitle, query, popularity)
		return score, nil
	})
}

// TitleSearchScore is the common stored and live plugin title relevance
// before any release-type or person expansion preference.
func TitleSearchScore(title, sortTitle, query string, popularity float64) (score float64, exact bool) {
	qNorm, qSort := core.FoldSearchText(query), core.TitleSortKey(query)
	tNorm, tSort := core.FoldSearchText(title), core.EffectiveSortTitle(title, sortTitle)
	switch {
	case qNorm != "" && (tNorm == qNorm || (qSort != "" && tSort == qSort)):
		score, exact = 1, true
	case qNorm != "" && (strings.HasPrefix(tNorm, qNorm) || (qSort != "" && strings.HasPrefix(tSort, qSort))):
		score = 0.90
	default:
		qTokens, tWords := core.FoldSearchWords(query), core.FoldSearchWords(title)
		switch {
		case len(qTokens) > 1 &&
			strings.Contains(" "+strings.Join(tWords, " ")+" ", " "+strings.Join(qTokens, " ")+" "):
			score = 0.89
		case len(qTokens) > 0 && !slices.ContainsFunc(qTokens, func(term string) bool {
			return !slices.ContainsFunc(tWords, func(word string) bool { return strings.HasPrefix(word, term) })
		}):
			score = 0.85
		case len(qTokens) > 1:
			score = 0.35
		default:
			score = 0.60
		}
	}
	if popularity > 0 {
		score += 0.08 * min(1, math.Log10(1+popularity)/6)
	}
	return score, exact
}

// StoredSearchRanks shares the FTS match and visibility policies with the
// regular plugin reader. It supplies only keys and ordering facts.
func (s *Service) StoredSearchRanks(ctx context.Context, q SearchQuery, policy TitleRankPolicy, resumable, global bool) (core.StoredPluginSearchRank, bool, error) {
	policy.TitleGenresIndexed, policy.GenresUnknown = s.titleGenresIndexed(ctx), s.genresUnknownIn(ctx, policy.Decl.Key)
	if q.CollectionID != 0 {
		return core.StoredPluginSearchRank{}, false, nil
	}
	tokens := tokenizeSearchQuery(q.Query)
	if len(tokens) == 0 {
		return core.StoredPluginSearchRank{}, true, nil
	}
	dialect := store.DialectOf(s.db)
	pg := dialect == store.Postgres
	sel, err := s.storedSearchSelection(ctx, q, tokens, pg)
	if err != nil || sel.empty {
		return core.StoredPluginSearchRank{}, true, err
	}
	key := pluginRatingKeySQL("i.seq")
	popularity := "CAST(COALESCE(" + positiveRankField(pg, []string{"popularity", "fans", "listeners"}, false) + ",0) AS DOUBLE PRECISION)"
	predicate, args := policy.predicate(dialect, key, popularity, positiveRankField(pg, policy.DurationFields(), true))
	if predicate == "0=1" {
		return core.StoredPluginSearchRank{}, true, nil
	}
	where := sel.where + " AND (" + predicate + ")"
	bind := append(sel.args, args...)
	if resumable {
		where += " AND EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=" + key + " AND w.view_offset_ns>0)"
		bind = append(bind, sel.viewerID)
	}
	bonus, bonusArgs := musicSearchBonusSQL(dialect, policy.MusicLevels)
	if pg {
		candidates := "SELECT " + key + " AS key,i.title,i.sort_title,i.year," + popularity + " AS popularity," +
			bonus + " AS music_bonus FROM " + sel.from + " WHERE " + where
		return postgresStoredSearchRanks(q, candidates, append(bonusArgs, bind...), global), true, nil
	}
	base := "ether_plugin_title_score(i.title,i.sort_title,?," + popularity + ")"
	score := base
	rankArgs := []any{q.Query, q.Query}
	if len(bonusArgs) > 0 {
		// An exact match is the only base score that can reach 1.
		score = "(" + base + "+CASE WHEN " + base + ">=1 THEN " + bonus + " ELSE 0 END)"
		rankArgs = append(rankArgs, q.Query)
		rankArgs = append(rankArgs, bonusArgs...)
	}
	if global {
		score = "MIN(1," + score + ")*0.82"
	}
	return core.StoredPluginSearchRank{
		SQL: "SELECT " + key + " AS key,ether_search_name_rank(?,i.title,i.year) AS name_rank," +
			score + " AS score," + popularity +
			" AS popularity FROM " + sel.from + " WHERE " + where,
		Args: append(rankArgs, bind...),
	}, true, nil
}

func musicSearchBonusSQL(dialect store.Dialect, levels map[core.MediaRole][]string) (string, []any) {
	var conditions []string
	var args []any
	if albums := levels[core.MediaRoleAlbum]; len(albums) > 0 {
		textValue := func(key string) string {
			if dialect == store.Postgres {
				return fmt.Sprintf("CASE WHEN jsonb_typeof(i.fields::jsonb -> '%s') = 'string' THEN i.fields::jsonb ->> '%s' END", key, key)
			}
			return fmt.Sprintf("CASE WHEN json_type(i.fields, '$.%s') = 'text' THEN json_extract(i.fields, '$.%s') END", key, key)
		}
		conditions = append(conditions, "WHEN i.level IN ("+store.Placeholders(len(albums))+") THEN CASE "+
			musicReleaseRankSQL(textValue, "i.title")+" WHEN 0 THEN 0.015 WHEN 1 THEN 0.006 ELSE 0 END")
		for _, level := range albums {
			args = append(args, level)
		}
	}
	if tracks := levels[core.MediaRoleTrack]; len(tracks) > 0 {
		conditions = append(conditions, "WHEN i.level IN ("+store.Placeholders(len(tracks))+") THEN 0.012")
		for _, level := range tracks {
			args = append(args, level)
		}
	}
	if len(conditions) == 0 {
		return "0.0", nil
	}
	return "CASE " + strings.Join(conditions, " ") + " ELSE 0.0 END", args
}
