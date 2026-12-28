package catalog

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/store"
)

// The indexes of catalog_titles.
//
// Every save of a title writes every index, so the table keeps one index per
// order a page can ask for and one per lookup, and no more:
//
//   - One index per sort order, (type, column, key), for movies, shows,
//     seasons and episodes, read in both directions. Pages order ties by
//     ascending key either way. Read backwards, the engine sorts the rows of
//     one tie at a time, which costs a page a few milliseconds.
//   - catalog_titles_children for everything below a series: its seasons, its
//     episodes, their counts and air dates.
//   - catalog_titles_type_key_page for counts and pages in key order.
//   - One index per identity (TMDB, IMDb, TVDB, titles, collection, artwork),
//     and partial indexes for the few rows some background work looks for.
//
// Popularity changes daily for most of the catalogue. Pages read it from
// catalog_rank; catalog_titles_popular serves the reads that need the live
// value.
//
// Before adding an index here, show the page it speeds up on a large library,
// with and without it, its size and what it adds to a title save.
const (
	// TitleIndexMigration builds the new indexes in version 2 and drops the
	// retired ones in version 3.
	TitleIndexMigration = "catalog_plex_client_cover"

	titleChildrenIndex = "catalog_titles_children"
	titleReleasedIndex = "catalog_titles_released"
	titlePopularIndex  = "catalog_titles_popular"

	// rankedChildren selects seasons and episodes with a popularity. TMDB
	// gives them none, so its index is empty (unrankedChildOrder).
	rankedChildrenIndex = "catalog_titles_ranked_children"
	rankedChildren      = "type IN ('season','episode') AND popularity<>0"

	titleIndexDDL = `
CREATE INDEX IF NOT EXISTS ` + titleChildrenIndex + ` ON catalog_titles(show_key,season,episode,key,type,adult,release_known,released_ts);
CREATE INDEX IF NOT EXISTS ` + titleReleasedIndex + ` ON catalog_titles(type,released_ts DESC,key,adult,browsable,release_known);
CREATE INDEX IF NOT EXISTS ` + titlePopularIndex + ` ON catalog_titles(type,popularity DESC,key) WHERE type IN ('movie','show');
CREATE INDEX IF NOT EXISTS ` + rankedChildrenIndex + ` ON catalog_titles(type,key) WHERE ` + rankedChildren + `;
`

	// titlePrefixIndexes find the names that start with something. SQLite's
	// name indexes are in byte order already; PostgreSQL's are in the
	// database's, where a prefix is not a range (scopedNamePrefix).
	titlePrefixIndexes = `
CREATE INDEX IF NOT EXISTS catalog_titles_title_prefix ON catalog_titles(type,(lower(title) COLLATE "C"),popularity DESC,key) WHERE adult=0;
CREATE INDEX IF NOT EXISTS catalog_titles_original_prefix ON catalog_titles(type,(lower(original_title) COLLATE "C"),popularity DESC,key) WHERE adult=0;
`
)

// retiredTitleIndexes maps every index catalog_titles no longer has to the
// one that serves its reads now, "" when a read needs none. indexedBy
// resolves a hint through it, so a query keeps naming the order it wants.
var retiredTitleIndexes = map[string]string{

	"catalog_arr_episode_tvdb":                        titleChildrenIndex,
	"catalog_calendar_first_episode":                  titleChildrenIndex,
	"catalog_discovery_episode_seek":                  titleChildrenIndex,
	"catalog_episode_key_by_season":                   titleChildrenIndex,
	"catalog_episode_key_by_show":                     titleChildrenIndex,
	"catalog_episode_parent_airing":                   titleChildrenIndex,
	"catalog_episode_parent_count":                    titleChildrenIndex,
	"catalog_episode_release_asc_by_season":           titleChildrenIndex,
	"catalog_episode_release_asc_by_show":             titleChildrenIndex,
	"catalog_episode_release_desc_by_season":          titleChildrenIndex,
	"catalog_episode_release_desc_by_show":            titleChildrenIndex,
	"catalog_episode_seek_fetched_at_asc_by_season":   titleChildrenIndex,
	"catalog_episode_seek_fetched_at_asc_by_show":     titleChildrenIndex,
	"catalog_episode_seek_fetched_at_desc_by_season":  titleChildrenIndex,
	"catalog_episode_seek_fetched_at_desc_by_show":    titleChildrenIndex,
	"catalog_episode_seek_popularity_asc_by_season":   titleChildrenIndex,
	"catalog_episode_seek_popularity_asc_by_show":     titleChildrenIndex,
	"catalog_episode_seek_popularity_desc_by_season":  titleChildrenIndex,
	"catalog_episode_seek_popularity_desc_by_show":    titleChildrenIndex,
	"catalog_episode_seek_rating_asc_by_season":       titleChildrenIndex,
	"catalog_episode_seek_rating_asc_by_show":         titleChildrenIndex,
	"catalog_episode_seek_rating_desc_by_season":      titleChildrenIndex,
	"catalog_episode_seek_rating_desc_by_show":        titleChildrenIndex,
	"catalog_episode_seek_runtime_sec_asc_by_season":  titleChildrenIndex,
	"catalog_episode_seek_runtime_sec_asc_by_show":    titleChildrenIndex,
	"catalog_episode_seek_runtime_sec_desc_by_season": titleChildrenIndex,
	"catalog_episode_seek_runtime_sec_desc_by_show":   titleChildrenIndex,
	"catalog_episode_seek_sequence_by_season":         titleChildrenIndex,
	"catalog_episode_seek_sequence_by_show":           titleChildrenIndex,
	"catalog_episode_seek_year_asc_by_season":         titleChildrenIndex,
	"catalog_episode_seek_year_asc_by_show":           titleChildrenIndex,
	"catalog_episode_seek_year_desc_by_season":        titleChildrenIndex,
	"catalog_episode_seek_year_desc_by_show":          titleChildrenIndex,
	"catalog_episode_show_title_asc_by_season":        titleChildrenIndex,
	"catalog_episode_show_title_asc_by_show":          titleChildrenIndex,
	"catalog_episode_show_title_desc_by_season":       titleChildrenIndex,
	"catalog_episode_show_title_desc_by_show":         titleChildrenIndex,
	"catalog_episode_show_title_tie_asc_by_season":    titleChildrenIndex,
	"catalog_episode_show_title_tie_asc_by_show":      titleChildrenIndex,
	"catalog_episode_show_title_tie_desc_by_season":   titleChildrenIndex,
	"catalog_episode_show_title_tie_desc_by_show":     titleChildrenIndex,
	"catalog_latest_show_episode":                     titleChildrenIndex,
	"catalog_plex_leaves_order":                       titleChildrenIndex,
	"catalog_plex_show_order":                         titleChildrenIndex,
	"catalog_season_show_key_page":                    titleChildrenIndex,
	"catalog_titles_episode_aired":                    titleChildrenIndex,
	"catalog_titles_episode_counts":                   titleChildrenIndex,
	"catalog_titles_episode_date_asc_by_season":       titleChildrenIndex,
	"catalog_titles_episode_date_asc_by_show":         titleChildrenIndex,
	"catalog_titles_episode_date_desc_by_season":      titleChildrenIndex,
	"catalog_titles_episode_date_desc_by_show":        titleChildrenIndex,
	"catalog_titles_episode_name_asc_by_season":       titleChildrenIndex,
	"catalog_titles_episode_name_asc_by_show":         titleChildrenIndex,
	"catalog_titles_episode_name_desc_by_season":      titleChildrenIndex,
	"catalog_titles_episode_name_desc_by_show":        titleChildrenIndex,
	"catalog_titles_rating_order_asc_by_season":       titleChildrenIndex,
	"catalog_titles_rating_order_asc_by_show":         titleChildrenIndex,
	"catalog_titles_rating_order_desc_by_season":      titleChildrenIndex,
	"catalog_titles_rating_order_desc_by_show":        titleChildrenIndex,
	"catalog_titles_season_aired_count":               titleChildrenIndex,
	"catalog_titles_season_episode_aired":             titleChildrenIndex,
	"catalog_titles_show":                             titleChildrenIndex,
	"catalog_titles_show_seasons":                     titleChildrenIndex,

	"catalog_episode_title_index":        "catalog_plex_cover_sort_title_asc",
	"catalog_plex_cover_sort_title_desc": "catalog_plex_cover_sort_title_asc",
	"catalog_season_title_index":         "catalog_plex_cover_sort_title_asc",
	"catalog_season_title_page_asc":      "catalog_plex_cover_sort_title_asc",
	"catalog_season_title_page_desc":     "catalog_plex_cover_sort_title_asc",
	"catalog_titles_episode_name_asc":    "catalog_plex_cover_sort_title_asc",
	"catalog_titles_episode_name_desc":   "catalog_plex_cover_sort_title_asc",
	"catalog_titles_type_browse_sort":    "catalog_plex_cover_sort_title_asc",

	"catalog_plex_cover_show_added_ts_desc": "catalog_plex_cover_show_added_ts_asc",
	"catalog_titles_type_browse_show_added": "catalog_plex_cover_show_added_ts_asc",
	"catalog_titles_union_show_added":       "catalog_plex_cover_show_added_ts_asc",
	"catalog_titles_union_show_added_asc":   "catalog_plex_cover_show_added_ts_asc",

	"catalog_calendar_movie_popularity":    titleReleasedIndex,
	"catalog_calendar_movies":              titleReleasedIndex,
	"catalog_calendar_season_date":         titleReleasedIndex,
	"catalog_hero_recent":                  titleReleasedIndex,
	"catalog_plex_cover_released_ts_asc":   titleReleasedIndex,
	"catalog_plex_cover_released_ts_desc":  titleReleasedIndex,
	"catalog_plex_shelf_order":             titleReleasedIndex,
	"catalog_search_root_release_scope":    titleReleasedIndex,
	"catalog_season_air_cursor":            titleReleasedIndex,
	"catalog_titles_episode_date_asc":      titleReleasedIndex,
	"catalog_titles_episode_date_desc":     titleReleasedIndex,
	"catalog_titles_episode_recent":        titleReleasedIndex,
	"catalog_titles_episode_release":       titleReleasedIndex,
	"catalog_titles_latest_movie":          titleReleasedIndex,
	"catalog_titles_season_released":       titleReleasedIndex,
	"catalog_titles_type_browse_released":  titleReleasedIndex,
	"catalog_titles_union_movie_added":     titleReleasedIndex,
	"catalog_titles_union_movie_added_asc": titleReleasedIndex,

	"catalog_episode_release_asc":    "catalog_plex_release_page_asc",
	"catalog_episode_release_desc":   "catalog_plex_release_page_asc",
	"catalog_plex_release_page_desc": "catalog_plex_release_page_asc",

	"catalog_browse_mixed_year":              "catalog_plex_cover_year_asc",
	"catalog_client_sort_year_asc":           "catalog_plex_cover_year_asc",
	"catalog_client_sort_year_asc_online":    "catalog_plex_cover_year_asc",
	"catalog_client_sort_year_desc":          "catalog_plex_cover_year_asc",
	"catalog_client_sort_year_desc_online":   "catalog_plex_cover_year_asc",
	"catalog_episode_seek_year_asc":          "catalog_plex_cover_year_asc",
	"catalog_episode_seek_year_desc":         "catalog_plex_cover_year_asc",
	"catalog_plex_cover_year_desc":           "catalog_plex_cover_year_asc",
	"catalog_titles_console_year_title":      "catalog_plex_cover_year_asc",
	"catalog_titles_console_year_title_page": "catalog_plex_cover_year_asc",
	"catalog_titles_type_browse_year":        "catalog_plex_cover_year_asc",
	"catalog_titles_type_year":               "catalog_plex_cover_year_asc",
	"catalog_titles_union_year":              "catalog_plex_cover_year_asc",
	"catalog_titles_year":                    "catalog_plex_cover_year_asc",

	"catalog_client_sort_rating_asc":          "catalog_plex_cover_rating_asc",
	"catalog_client_sort_rating_asc_online":   "catalog_plex_cover_rating_asc",
	"catalog_client_sort_rating_desc":         "catalog_plex_cover_rating_asc",
	"catalog_client_sort_rating_desc_online":  "catalog_plex_cover_rating_asc",
	"catalog_episode_seek_rating_asc":         "catalog_plex_cover_rating_asc",
	"catalog_episode_seek_rating_desc":        "catalog_plex_cover_rating_asc",
	"catalog_plex_cover_rating_desc":          "catalog_plex_cover_rating_asc",
	"catalog_titles_type_browse_rating":       "catalog_plex_cover_rating_asc",
	"catalog_titles_type_browse_rating_adult": "catalog_plex_cover_rating_asc",

	"catalog_client_sort_runtime_sec_asc":         "catalog_plex_cover_runtime_sec_asc",
	"catalog_client_sort_runtime_sec_asc_online":  "catalog_plex_cover_runtime_sec_asc",
	"catalog_client_sort_runtime_sec_desc":        "catalog_plex_cover_runtime_sec_asc",
	"catalog_client_sort_runtime_sec_desc_online": "catalog_plex_cover_runtime_sec_asc",
	"catalog_episode_seek_runtime_sec_asc":        "catalog_plex_cover_runtime_sec_asc",
	"catalog_episode_seek_runtime_sec_desc":       "catalog_plex_cover_runtime_sec_asc",
	"catalog_plex_cover_runtime_sec_desc":         "catalog_plex_cover_runtime_sec_asc",
	"catalog_titles_type_browse_runtime":          "catalog_plex_cover_runtime_sec_asc",
	"catalog_titles_type_runtime":                 "catalog_plex_cover_runtime_sec_asc",

	"catalog_client_sort_fetched_at_asc":         "catalog_plex_cover_fetched_at_asc",
	"catalog_client_sort_fetched_at_asc_online":  "catalog_plex_cover_fetched_at_asc",
	"catalog_client_sort_fetched_at_desc":        "catalog_plex_cover_fetched_at_asc",
	"catalog_client_sort_fetched_at_desc_online": "catalog_plex_cover_fetched_at_asc",
	"catalog_episode_seek_fetched_at_asc":        "catalog_plex_cover_fetched_at_asc",
	"catalog_episode_seek_fetched_at_desc":       "catalog_plex_cover_fetched_at_asc",
	"catalog_plex_cover_fetched_at_desc":         "catalog_plex_cover_fetched_at_asc",
	"catalog_titles_episode_updated":             "catalog_plex_cover_fetched_at_asc",
	"catalog_titles_season_updated":              "catalog_plex_cover_fetched_at_asc",
	"catalog_titles_type_browse_updated":         "catalog_plex_cover_fetched_at_asc",

	"catalog_browse_rating_order_asc":  "catalog_titles_rating_order_asc",
	"catalog_browse_rating_order_desc": "catalog_titles_rating_order_asc",
	"catalog_titles_rating_order_desc": "catalog_titles_rating_order_asc",

	"catalog_episode_show_title_desc":     "catalog_episode_show_title_asc",
	"catalog_episode_show_title_tie_asc":  "catalog_episode_show_title_asc",
	"catalog_episode_show_title_tie_desc": "catalog_episode_show_title_asc",

	"catalog_season_added_desc": "catalog_season_added_asc",

	"catalog_season_premiere_desc": "catalog_season_premiere_asc",

	"catalog_franchise_member_order":   "catalog_titles_collection",
	"catalog_titles_collection_newest": "catalog_titles_collection",

	"catalog_titles_type_browse_count": titleReleasedIndex,

	"catalog_episode_count_keys":                   "",
	"catalog_episode_number_asc":                   "",
	"catalog_episode_number_desc":                  "",
	"catalog_episode_parent_admission":             "",
	"catalog_episode_seek_popularity_asc":          "",
	"catalog_episode_seek_popularity_desc":         "",
	"catalog_episode_seek_sequence":                "",
	"catalog_root_rating_order_asc":                "",
	"catalog_root_rating_order_desc":               "",
	"catalog_scoped_original_title_rank_0":         "",
	"catalog_scoped_original_title_rank_1":         "",
	"catalog_scoped_original_title_rank_2":         "",
	"catalog_scoped_original_title_rank_3":         "",
	"catalog_scoped_title_rank_0":                  "",
	"catalog_scoped_title_rank_1":                  "",
	"catalog_scoped_title_rank_2":                  "",
	"catalog_scoped_title_rank_3":                  "",
	"catalog_search_imdb_identity":                 "",
	"catalog_search_tvdb_identity":                 "",
	"catalog_season_number_asc":                    "",
	"catalog_season_number_desc":                   "",
	"catalog_season_popularity_asc":                "",
	"catalog_season_popularity_desc":               "",
	"catalog_titles_browse_rating_presence":        "",
	"catalog_titles_browse_warm":                   "",
	"catalog_titles_child_pop":                     "",
	"catalog_titles_console_candidate_page":        "",
	"catalog_titles_console_language_votes_page":   "",
	"catalog_titles_console_pop_page":              "",
	"catalog_titles_console_status":                "",
	"catalog_titles_console_votes":                 "",
	"catalog_titles_rule_rating":                   "",
	"catalog_titles_season_key":                    "",
	"catalog_titles_type_browse_added":             "",
	"catalog_titles_type_browse_added_adult":       "",
	"catalog_titles_type_browse_content_rating":    "",
	"catalog_titles_type_browse_lang":              "",
	"catalog_titles_type_browse_language_released": "",
	"catalog_titles_type_browse_pop":               "",
	"catalog_titles_type_lang":                     "",
	"catalog_titles_type_status":                   "",
	"catalog_titles_union_rating":                  "",
	"catalog_titles_warm_queue":                    "",
}

// previousTitleIndexes are the retired indexes that a database from v0.4.0 or v0.4.1 can
// have, also one that never finished v0.4.1's own exchange of title indexes. On SQLite
// they all stay there: v0.4.1 names half of them in its statements, and dropping one holds
// the writer for as long as its pages take. With them a save writes about as many indexes
// as it did in v0.4.1. Those v0.4.1 names are true: whole or put together, in a server
// that made its exchange and in one that never did.
var previousTitleIndexes = map[string]bool{
	"catalog_arr_episode_tvdb":                     false,
	"catalog_browse_mixed_year":                    true,
	"catalog_calendar_first_episode":               false,
	"catalog_calendar_movies":                      false,
	"catalog_episode_number_asc":                   true,
	"catalog_episode_number_desc":                  true,
	"catalog_episode_show_title_desc":              true,
	"catalog_episode_title_index":                  true,
	"catalog_hero_recent":                          true,
	"catalog_plex_shelf_order":                     true,
	"catalog_plex_show_order":                      false,
	"catalog_season_added_desc":                    true,
	"catalog_season_air_cursor":                    true,
	"catalog_season_number_asc":                    true,
	"catalog_season_number_desc":                   true,
	"catalog_season_premiere_desc":                 true,
	"catalog_season_title_index":                   true,
	"catalog_titles_browse_rating_presence":        false,
	"catalog_titles_browse_warm":                   true,
	"catalog_titles_child_pop":                     false,
	"catalog_titles_collection_newest":             false,
	"catalog_titles_console_language_votes_page":   true,
	"catalog_titles_console_pop_page":              true,
	"catalog_titles_console_status":                false,
	"catalog_titles_console_votes":                 false,
	"catalog_titles_console_year_title":            true,
	"catalog_titles_console_year_title_page":       true,
	"catalog_titles_episode_aired":                 true,
	"catalog_titles_episode_counts":                true,
	"catalog_titles_episode_date_asc":              true,
	"catalog_titles_episode_date_desc":             true,
	"catalog_titles_episode_name_asc":              true,
	"catalog_titles_episode_name_desc":             true,
	"catalog_titles_episode_recent":                true,
	"catalog_titles_episode_release":               false,
	"catalog_titles_episode_updated":               false,
	"catalog_titles_season_episode_aired":          true,
	"catalog_titles_season_key":                    false,
	"catalog_titles_season_released":               false,
	"catalog_titles_season_updated":                false,
	"catalog_titles_show":                          true,
	"catalog_titles_show_seasons":                  true,
	"catalog_titles_type_browse_added":             false,
	"catalog_titles_type_browse_added_adult":       false,
	"catalog_titles_type_browse_content_rating":    false,
	"catalog_titles_type_browse_count":             true,
	"catalog_titles_type_browse_lang":              false,
	"catalog_titles_type_browse_language_released": false,
	"catalog_titles_type_browse_pop":               false,
	"catalog_titles_type_browse_rating":            false,
	"catalog_titles_type_browse_rating_adult":      false,
	"catalog_titles_type_browse_released":          false,
	"catalog_titles_type_browse_runtime":           false,
	"catalog_titles_type_browse_show_added":        false,
	"catalog_titles_type_browse_sort":              true,
	"catalog_titles_type_browse_updated":           false,
	"catalog_titles_type_browse_year":              true,
	"catalog_titles_type_lang":                     false,
	"catalog_titles_type_runtime":                  false,
	"catalog_titles_type_status":                   false,
	"catalog_titles_type_year":                     true,
	"catalog_titles_warm_queue":                    true,
	"catalog_titles_year":                          false,
}

func init() {
	store.Register(TitleIndexMigration, 2, titleIndexDDL)
	store.RegisterDialect(TitleIndexMigration, 2, store.Postgres, titleIndexDDL+titlePrefixIndexes)
	names := make([]string, 0, len(retiredTitleIndexes))
	for name := range retiredTitleIndexes {
		names = append(names, name)
	}
	slices.Sort(names)
	retired := make([]store.RetiredIndex, len(names))
	for i, name := range names {
		retired[i].Name = name
		if named, previous := previousTitleIndexes[name]; previous {
			retired[i].Stays, retired[i].Named = store.SQLite, named
		}
	}
	store.RetireIndexes(TitleIndexMigration, 3, append(retired,
		// The same as catalog_genres_folded_key. PostgreSQL has dropped it.
		store.RetiredIndex{Name: "catalog_genres_snapshot_fold", Only: store.SQLite},
		// The unique index finds a title's few names.
		store.RetiredIndex{Name: "catalog_lexeme_key_fields", Only: store.SQLite})...)
}

// newTitleIndexes are the indexes an upgrade builds after the server
// listens. Until one is in, a query runs without its hint and the planner
// picks among the indexes the previous release left.
var newTitleIndexes = []string{
	titleChildrenIndex, titleReleasedIndex, titlePopularIndex, rankedChildrenIndex,
	"catalog_plex_cover_sort_title_asc", "catalog_plex_cover_show_added_ts_asc", "catalog_plex_cover_year_asc",
	"catalog_plex_cover_rating_asc", "catalog_plex_cover_runtime_sec_asc", "catalog_plex_cover_fetched_at_asc",
	"catalog_plex_release_page_asc", "catalog_titles_rating_order_asc",
	weightedRatingIndex(false), weightedRatingIndex(true),
}

// titleIndexReady reports whether one of newTitleIndexes can be read.
func (c *Catalog) titleIndexReady(ctx context.Context, index string) (bool, error) {
	if store.DialectOf(c.db) == store.Postgres {
		return store.Applied(ctx, c.db, TitleIndexMigration, 2)
	}
	missing := c.titleIndexesMissing.Load()
	return missing == nil || !(*missing)[index], nil
}

// oldIndexedBy is indexedBy, but names the retired index itself while the one
// that replaces it is still to be built. It is for queries that a planner
// without statistics gets badly wrong. The upgrade can drop the index before
// LoadTitleIndexes has seen its replacement: the caller asks again without it.
func (c *Catalog) oldIndexedBy(index string) string {
	if hint := c.indexedBy(index); hint != "" {
		return hint
	}
	if old := c.titleIndexesOld.Load(); old != nil && (*old)[index] {
		return " INDEXED BY " + index + " "
	}
	return ""
}

// LoadTitleIndexes reads which of newTitleIndexes and keysetIndex the schema holds, so
// that queries take their hints as the upgrade builds them. It reads the schema
// only, and nothing once all of them are there.
func (c *Catalog) LoadTitleIndexes(ctx context.Context) error {
	if store.DialectOf(c.db) == store.Postgres || c.titleIndexesMissing.Load() == nil {
		return nil
	}
	missing, old := map[string]bool{keysetIndex: true}, map[string]bool{}
	for _, name := range newTitleIndexes {
		missing[name] = true
	}
	rows, err := c.db.QueryContext(ctx, `SELECT name FROM main.sqlite_schema WHERE type='index' AND tbl_name='catalog_titles'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		delete(missing, name)
		if _, retired := retiredTitleIndexes[name]; retired {
			old[name] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(missing) == 0 {
		c.titleIndexesMissing.Store(nil)
		c.titleIndexesOld.Store(nil)
		return nil
	}
	c.titleIndexesMissing.Store(&missing)
	c.titleIndexesOld.Store(&old)
	// The upgrade reads them again as it builds. A repair does it for one
	// that was lost.
	store.OnIndexRepaired(c.db, func() {
		if err := c.LoadTitleIndexes(context.Background()); err != nil && c.log != nil {
			c.log.Warn("catalog: read the title indexes", "err", err)
		}
	})
	return nil
}
