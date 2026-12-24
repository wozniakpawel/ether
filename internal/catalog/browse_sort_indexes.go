package catalog

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "catalog_browse_sort"
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, `
CREATE INDEX catalog_episode_title_index ON catalog_titles(sort_title,episode,key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_season_title_index ON catalog_titles(sort_title,season,key) WHERE type='season' AND adult=0;
CREATE INDEX catalog_episode_number_asc ON catalog_titles(episode,key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_episode_number_desc ON catalog_titles(episode DESC,key) WHERE type='episode' AND adult=0;
CREATE INDEX catalog_season_number_asc ON catalog_titles(season,key) WHERE type='season' AND adult=0;
CREATE INDEX catalog_season_number_desc ON catalog_titles(season DESC,key) WHERE type='season' AND adult=0;
CREATE INDEX catalog_browse_mixed_year ON catalog_titles(type,adult,year,sort_title,key);
`)
	// Revision 2 was shipped to the verification branch. Its index competed
	// with primary-key lookups in unrelated reads.
	store.Register(component, 2, "SELECT 1;")
	store.Register(component, 3, "DROP INDEX IF EXISTS catalog_titles_rating_key_page;")
	store.Register(component, 4, "SELECT 1;")
	// The positive rating-key expression belongs to this page query alone.
	// A key equality or range in another query cannot imply the cast
	// predicate, so these indexes cannot compete with its point lookups.
	store.RegisterDialect(component, 4, store.Postgres, `
CREATE INDEX catalog_titles_plex_key_type ON catalog_titles(type,key)
    INCLUDE (browsable,release_known,released_ts,show_key,season,child_count,manual_type)
    WHERE adult=0 AND CAST(key AS NUMERIC)>0;
CREATE INDEX catalog_titles_plex_key_roots ON catalog_titles(key)
    INCLUDE (type,browsable,release_known,released_ts)
    WHERE adult=0 AND CAST(key AS NUMERIC)>0 AND type IN ('movie','show');
`)
	store.Register(component, 5, `
CREATE INDEX catalog_season_show_key_page ON catalog_titles(show_key,key) WHERE type='season' AND adult=0;
CREATE INDEX catalog_season_title_page_asc ON catalog_titles(sort_title ASC,key ASC) WHERE type='season' AND adult=0;
CREATE INDEX catalog_season_title_page_desc ON catalog_titles(sort_title DESC,key ASC) WHERE type='season' AND adult=0;
`)
}

func init() {
	const component = "catalog_plex_release_page"
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, `
CREATE INDEX catalog_plex_release_page_asc ON catalog_titles(type,adult,(released_ts=0),released_ts ASC,key DESC,browsable,release_known);
CREATE INDEX catalog_plex_release_page_desc ON catalog_titles(type,adult,(released_ts=0),released_ts DESC,key ASC,browsable,release_known);
`)
}

func plexReleasePageOrder(q core.BrowseQuery) (index, order string) {
	if q.Sort != core.SortReleased || len(q.SecondarySorts) != 0 ||
		(q.Filter.Type != core.TypeMovie && q.Filter.Type != core.TypeShow) ||
		q.AfterKey != 0 || q.Filter.IncludeKeys != nil || ownedLibrarySource(q.Filter) {
		return "", ""
	}
	if q.Desc {
		return "catalog_plex_release_page_desc", "(t.released_ts=0), t.released_ts DESC"
	}
	return "catalog_plex_release_page_asc", "(t.released_ts=0), t.released_ts ASC"
}

func init() {
	const component = "catalog_plex_client_cover"
	var ddl strings.Builder
	for _, column := range []string{"sort_title", "show_added_ts", "year", "rating", "runtime_sec", "fetched_at", "released_ts"} {
		for _, desc := range []bool{false, true} {
			dir := " ASC"
			if desc {
				dir = " DESC"
			}
			extra := ",browsable,release_known,released_ts,content_rating_rank"
			if column == "released_ts" {
				extra = ",browsable,release_known,content_rating_rank"
			}
			ddl.WriteString("CREATE INDEX " + plexClientCoverName(column, desc) + " ON catalog_titles(type,adult," + column + dir + ",key ASC" + extra + ");\n")
		}
	}
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, ddl.String())
}

func plexClientCoverName(column string, desc bool) string {
	if desc {
		return "catalog_plex_cover_" + column + "_desc"
	}
	return "catalog_plex_cover_" + column + "_asc"
}

func plexClientCoverIndex(q core.BrowseQuery) string {
	if (q.Filter.Type != core.TypeMovie && q.Filter.Type != core.TypeShow) || len(q.SecondarySorts) != 0 || len(q.SortTerms) != 0 {
		return ""
	}
	// Rating pages walk catalog_titles_rating_weighted_*; the planner
	// finds them (rating_weighted.go).
	switch q.Sort {
	case core.SortTitle, core.SortAdded, core.SortYear, core.SortDuration, core.SortUpdated:
		column := strings.TrimPrefix(browseSortColumn("t", q.Filter.Type, q.Sort), "t.")
		return plexClientCoverName(column, q.Desc)
	default:
		return ""
	}
}
