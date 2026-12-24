package catalog

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog", 67, `
		CREATE INDEX catalog_genres_folded_key ON catalog_genres(LOWER(genre), key);
		CREATE INDEX catalog_studios_folded_key ON catalog_studios(LOWER(studio), key);`)
}

func (c *Catalog) collectionCardQuery(ctx context.Context, f core.Filter, id int64, facet, value string, anyPersonal *core.FilterGroup, releaseMode string, lookahead, facetLimit int) (from, where, position string, args []any, err error) {
	f = c.viewerPaging(ctx, normalizeConsoleFilter(f))
	f.CatalogCandidates = false
	upcoming := releaseMode == "mixed" || releaseMode == "upcoming"
	where, args, err = c.browseWhereMode(ctx, f, upcoming)
	if err != nil {
		return "", "", "", nil, err
	}
	if upcoming {
		rules, ruleArgs := c.browseViewerRules(ctx, f)
		if len(rules) > 0 {
			where += " AND " + strings.Join(rules, " AND ")
			args = append(args, ruleArgs...)
		}
		now := c.now()
		where += " AND t.adult=0 AND t.release_known=1 AND t.released_ts<=?"
		args = append(args, now.AddDate(0, 0, lookahead).Unix())
		if releaseMode == "upcoming" {
			where += " AND t.released_ts>?"
			args = append(args, now.Unix())
		}
	}
	from, position = "collections_members m", "m.pos"
	seek, bind := "m.spec_id=? AND m.shared=1", []any{id}
	d := store.DialectOf(c.db)
	switch facet {
	case "genre":
		from, position = "catalog_genres m", "m.key"
		seek, bind = store.FoldShadowEqSQL(d, "m.genre", "m.genre_fold", value)
	case "studio":
		from, position = "catalog_studios m", "m.key"
		seek, bind = store.FoldShadowEqSQL(d, "m.studio", "m.studio_fold", value)
	case "":
		if anyPersonal != nil {
			expr, values, err := c.compileBrowseGroup(ctx, anyPersonal, "t", 0, f.Type)
			if err != nil {
				return "", "", "", nil, err
			}
			seek = "m.spec_id=? AND (m.shared=1 OR (" + expr + "))"
			bind = append(bind, values...)
		}
	}
	if facet != "" && facetLimit > 0 {
		// Bound a dynamic facet before joining against the catalogue or
		// applying viewer predicates. Persisted collections already have a cap.
		from = "(SELECT key FROM " + from + " WHERE " + seek + " ORDER BY key LIMIT ?) m"
		seek = "1=1"
		bind = append(bind, facetLimit)
	}
	// Keep SQLite on the narrow member/facet index instead of a catalogue-wide index.
	return from + " CROSS JOIN catalog_titles t", "t.key=m.key AND (" + seek + ") AND " + where, position, append(bind, args...), nil
}

// CollectionCardMemberExists compiles admission for persisted catalogue
// members. It evaluates the current viewer's personal rules and release
// window before a card consumes a slot in the outer collection page.
func (c *Catalog) CollectionCardMemberExists(ctx context.Context, f core.Filter, viewer int64) (string, []any, error) {
	f = c.viewerPaging(ctx, normalizeConsoleFilter(f))
	f.CatalogCandidates = false
	released, releasedArgs, err := c.browseWhereMode(ctx, f, false)
	if err != nil {
		return "", nil, err
	}
	future, futureArgs, err := c.browseWhereMode(ctx, f, true)
	if err != nil {
		return "", nil, err
	}
	rules, ruleArgs := c.browseViewerRules(ctx, f)
	if len(rules) > 0 {
		future += " AND " + strings.Join(rules, " AND ")
		futureArgs = append(futureArgs, ruleArgs...)
	}
	d := store.DialectOf(c.db)
	mode := "COALESCE(" + store.JSONText(d, "collections_specs.spec_json", "releaseMode") + ",'')"
	lookahead := "COALESCE(" + store.JSONInt(d, "collections_specs.spec_json", "lookaheadDays") + ",0)"
	now := c.now()
	query := `EXISTS (SELECT 1 FROM collections_members m CROSS JOIN catalog_titles t
		LEFT JOIN state_watch w ON w.user_id=? AND w.rating_key=t.key
		WHERE m.spec_id=collections_specs.id AND t.key=m.key
		AND ` + CollectionCardPersonalPredicate(d, "m.shared") + `
		AND ((` + mode + ` NOT IN ('mixed','upcoming') AND ` + released + `)
			OR (` + mode + ` IN ('mixed','upcoming') AND ` + future + `
				AND t.adult=0 AND t.release_known=1 AND t.released_ts<=?+86400*` + lookahead + `
				AND (` + mode + `<>'upcoming' OR t.released_ts>?))))`
	args := append([]any{viewer}, releasedArgs...)
	args = append(args, futureArgs...)
	return query, append(args, now.Unix(), now.Unix()), nil
}

// CollectionCardPersonalPredicate evaluates saved watch rules for a member.
// The caller joins the viewer's state_watch row as w.
func CollectionCardPersonalPredicate(d store.Dialect, shared string) string {
	match := "COALESCE(" + store.JSONText(d, "collections_specs.spec_json", "match") + ",'all')"
	return "(((" + match + "='any' AND (" + shared + "=1 OR " + cardPersonalSQL(d, "rules", false) + ")) OR (" +
		match + "<>'any' AND " + shared + "=1 AND NOT " + cardPersonalSQL(d, "rules", true) + ")) AND NOT " +
		cardPersonalSQL(d, "exclude", false) + ")"
}

func cardPersonalSQL(d store.Dialect, list string, reject bool) string {
	array := "json_each(collections_specs.spec_json,'$." + list + "') r"
	if d == store.Postgres {
		expr := "CAST(collections_specs.spec_json AS json)->'" + list + "'"
		array = "json_array_elements(CASE WHEN json_typeof(" + expr + ")='array' THEN " + expr + " ELSE CAST('[]' AS json) END) r(value)"
	}
	field := store.JSONText(d, "r.value", "field")
	op := store.JSONText(d, "r.value", "op")
	value := store.JSONText(d, "r.value", "value")
	compare := "="
	if reject {
		compare = "<>"
	}
	return "EXISTS (SELECT 1 FROM " + array + " WHERE " + field + " IN ('watched','inProgress')" +
		" AND (CASE WHEN " + field + "='watched' THEN COALESCE(w.view_count,0)>0 ELSE" +
		" COALESCE(w.view_offset_ns,0)>0 OR (COALESCE(w.reading_locator,'')<>'' AND w.reading_fraction>0 AND w.reading_fraction<0.98) END)" + compare +
		" ((CAST(" + value + " AS TEXT) IN ('1','true')) <> (" + op + "='isNot')))"
}

// CollectionCardFacetExists applies the ordinary viewer filter to a facet
// selected by the outer collection document.
func (c *Catalog) CollectionCardFacetExists(ctx context.Context, f core.Filter, field, value string) (string, []any, error) {
	f = c.viewerPaging(ctx, normalizeConsoleFilter(f))
	f.CatalogCandidates = false
	where, args, err := c.browseWhereMode(ctx, f, false)
	if err != nil {
		return "", nil, err
	}
	probe := func(table, name string) string {
		match := "LOWER(m." + name + ")=LOWER(" + value + ")"
		if store.DialectOf(c.db) == store.SQLite {
			match = "(LOWER(m." + name + ")=unicode_lower(" + value + ") OR m." + name + "_fold=unicode_lower(" + value + "))"
		}
		return "EXISTS (SELECT 1 FROM " + table + " m CROSS JOIN catalog_titles t WHERE t.key=m.key AND " + match + " AND " + where + ")"
	}
	return "((" + field + "='genre' AND " + probe("catalog_genres", "genre") + ") OR (" +
		field + "='studio' AND " + probe("catalog_studios", "studio") + "))", append(append([]any(nil), args...), args...), nil
}

// CollectionCardSample reads one authorized artwork record without loading members.
func (c *Catalog) CollectionCardSample(ctx context.Context, f core.Filter, id int64, facet, value string, anyPersonal *core.FilterGroup, releaseMode string, lookahead int) (core.Title, error) {
	from, where, _, args, err := c.collectionCardQuery(ctx, f, id, facet, value, anyPersonal, releaseMode, lookahead, 0)
	if err != nil {
		return core.Title{}, err
	}
	query := "SELECT t.key,t.type,t.poster,t.backdrop FROM " + from + " WHERE " + where + " LIMIT 1"
	var sample core.Title
	err = c.db.QueryRowContext(ctx, query, args...).Scan(&sample.Key, &sample.Type, &sample.PosterPath, &sample.BackdropPath)
	if errors.Is(err, sql.ErrNoRows) {
		return core.Title{}, nil
	}
	return sample, err
}

// CollectionCardMembers seeks one page in persisted member order (facet key
// order for local facet collections). Only the selected page is hydrated.
func (c *Catalog) CollectionCardMembers(ctx context.Context, f core.Filter, id int64, facet, value string, anyPersonal *core.FilterGroup, releaseMode string, lookahead int, after int64, limit int) ([]core.CollectionCardMember, error) {
	return c.collectionCardMembers(ctx, f, id, facet, value, anyPersonal, releaseMode, lookahead, after, limit, 0)
}

// CollectionLayoutMembers reads the bounded candidate window used by collection page rows.
func (c *Catalog) CollectionLayoutMembers(ctx context.Context, f core.Filter, id int64, facet, value string, anyPersonal *core.FilterGroup, releaseMode string, lookahead, limit, candidateLimit int) ([]core.CollectionCardMember, error) {
	return c.collectionCardMembers(ctx, f, id, facet, value, anyPersonal, releaseMode, lookahead, -1, limit, candidateLimit)
}

func (c *Catalog) collectionCardMembers(ctx context.Context, f core.Filter, id int64, facet, value string, anyPersonal *core.FilterGroup, releaseMode string, lookahead int, after int64, limit, facetLimit int) ([]core.CollectionCardMember, error) {
	from, where, position, args, err := c.collectionCardQuery(ctx, f, id, facet, value, anyPersonal, releaseMode, lookahead, facetLimit)
	if err != nil {
		return nil, err
	}
	selectClause := "SELECT "
	if facet != "" {
		// Facet rows can contain multiple spellings of the same value.
		selectClause = "SELECT DISTINCT "
	}
	query := selectClause + position + ",t.key,t.added_at FROM " + from + " WHERE " + where +
		" AND " + position + ">? ORDER BY " + position + " LIMIT ?"
	rows, err := c.db.QueryContext(ctx, query, append(args, after, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []core.CollectionCardMember
	for rows.Next() {
		var member core.CollectionCardMember
		var added int64
		if err := rows.Scan(&member.Position, &member.Key, &added); err != nil {
			return nil, err
		}
		if added != 0 {
			member.CatalogAddedAt = time.Unix(added, 0)
		}
		members = append(members, member)
	}
	return members, rows.Err()
}

// CollectionCardCount counts indexed members under the same predicates as
// the read page. The collection's configured limit is applied before counting.
func (c *Catalog) CollectionCardCount(ctx context.Context, f core.Filter, id int64, facet, value string, anyPersonal *core.FilterGroup, releaseMode string, lookahead, limit int) (int, error) {
	from, where, _, args, err := c.collectionCardQuery(ctx, f, id, facet, value, anyPersonal, releaseMode, lookahead, 0)
	if err != nil {
		return 0, err
	}
	query := "SELECT COUNT(*) FROM (SELECT DISTINCT t.key FROM " + from + " WHERE " + where
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	var count int
	err = c.db.QueryRowContext(ctx, query+") visible_members", args...).Scan(&count)
	return count, err
}

// SortedCollectionCardPage applies browse ordering to the authorized member
// keys and hydrates only the requested page. The authored cap selects members
// in the original order before the client changes their display order.
func (c *Catalog) SortedCollectionCardPage(ctx context.Context, filters []core.Filter, query core.BrowseQuery, id int64, facet, value string, anyPersonal *core.FilterGroup, releaseMode string, lookahead, cap int) (core.Page, error) {
	return c.collectionCardPage(ctx, filters, query, id, facet, value, anyPersonal, releaseMode, lookahead, cap, false)
}

func (c *Catalog) AuthoredCollectionCardPage(ctx context.Context, filters []core.Filter, query core.BrowseQuery, id int64, facet, value string, anyPersonal *core.FilterGroup, releaseMode string, lookahead, cap int) (core.Page, error) {
	return c.collectionCardPage(ctx, filters, query, id, facet, value, anyPersonal, releaseMode, lookahead, cap, true)
}

func (c *Catalog) collectionCardPage(ctx context.Context, filters []core.Filter, query core.BrowseQuery, id int64, facet, value string, anyPersonal *core.FilterGroup, releaseMode string, lookahead, cap int, authored bool) (core.Page, error) {
	if len(filters) == 0 {
		return core.Page{TotalExact: true}, nil
	}
	var parts []string
	var args []any
	for _, filter := range filters {
		from, where, pos, bind, err := c.collectionCardQuery(ctx, filter, id, facet, value, anyPersonal, releaseMode, lookahead, 0)
		if err != nil {
			return core.Page{}, err
		}
		parts = append(parts, "SELECT DISTINCT t.key,t.type, "+pos+" AS member_position FROM "+from+" WHERE "+where)
		args = append(args, bind...)
	}
	members := "SELECT * FROM (" + strings.Join(parts, " UNION ALL ") + ") candidates ORDER BY member_position LIMIT ?"
	args = append(args, cap)
	return c.sortedCollectionMembers(ctx, query, id, releaseMode, members, args, authored)
}

// SortedCollectionCardWindow reorders a collection whose authored membership
// depends on a viewer's ranking or the current rotation. Its keys and
// positions were selected under the same indexed card policy.
func (c *Catalog) SortedCollectionCardWindow(ctx context.Context, query core.BrowseQuery, id int64, releaseMode string, window []core.CollectionCardMember) (core.Page, error) {
	if len(window) == 0 {
		return core.Page{TotalExact: true}, nil
	}
	// Membership is already validated and consists only of typed integer
	// keys and ordinals. A VALUES relation avoids per-item bind parameters.
	var values []string
	for _, member := range window {
		values = append(values, "("+strconv.FormatInt(int64(member.Key), 10)+","+strconv.FormatInt(member.Position, 10)+")")
	}
	members := "WITH selected(key, member_position) AS (VALUES " + strings.Join(values, ",") + ") SELECT selected.*, t.type FROM selected" + c.orderedJoin() + "catalog_titles t ON t.key=selected.key"
	return c.sortedCollectionMembers(ctx, query, id, releaseMode, members, nil, false)
}

func (c *Catalog) sortedCollectionMembers(ctx context.Context, query core.BrowseQuery, id int64, releaseMode, members string, args []any, authored bool) (core.Page, error) {
	view := query.Filter
	view.CatalogViewerID = 0
	viewType := view.Type
	view.Type = ""
	// The members already passed the viewer's browse filter, so a watched
	// state on its own only needs its own predicate.
	var watched *core.FilterGroup
	if g := view.Group; g != nil && (watchedOnly(*g) || unwatchedOnly(*g)) {
		watched, view.Group = g, nil
	}
	if reflect.ValueOf(view).IsZero() {
		if viewType != "" {
			members = "SELECT * FROM (" + members + ") capped WHERE capped.type=?"
			args = append(args, viewType)
		}
		if watched != nil {
			where, bind, err := c.compileBrowseGroup(ctx, watched, "t", 0, viewType)
			if err != nil {
				return core.Page{}, err
			}
			members = "SELECT capped.* FROM (" + members + ") capped" + c.orderedJoin() + "catalog_titles t ON t.key=capped.key WHERE " + where
			args = append(args, bind...)
		}
	} else {
		where, bind, err := c.browseWhereMode(ctx, c.viewerPaging(ctx, query.Filter), releaseMode == "mixed" || releaseMode == "upcoming")
		if err != nil {
			return core.Page{}, err
		}
		members = "SELECT capped.* FROM (" + members + ") capped" + c.orderedJoin() + "catalog_titles t ON t.key=capped.key WHERE " + where
		args = append(args, bind...)
	}
	var total int
	if err := c.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+members+") admitted", args...).Scan(&total); err != nil {
		return core.Page{}, err
	}
	page := core.Page{Total: total, TotalExact: true}
	if query.Offset >= total || query.Limit <= 0 {
		return page, nil
	}
	from := "(" + members + ") admitted" + c.orderedJoin() + "catalog_titles t ON t.key=admitted.key"
	// Authored pages always keep membership order; other member pages
	// read it ascending unless the client asked for the reverse.
	order := "admitted.member_position ASC"
	if query.Desc && !authored {
		order = "admitted.member_position DESC"
	}
	if len(query.SortTerms) > 0 {
		query.Filter.CollectionMembers = id
		sort := c.compileBrowseSort(ctx, query, "t", from)
		from, order = sort.from, strings.Join(sort.expressions, ", ")
	}
	items, err := c.queryPagedTitles(ctx, "SELECT "+prefixedCols("t")+" FROM "+from+" ORDER BY "+order+" LIMIT ? OFFSET ?", append(args, query.Limit, query.Offset)...)
	page.Items = items
	return page, err
}
