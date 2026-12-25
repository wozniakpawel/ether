package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	sqliteMovieLabelNameIndex = "catalog_titles_movie_label_name"
	sqliteMovieLabelShowIndex = titleChildrenIndex
	sqliteMovieLabelTagIndex  = "catalog_owner_tags_value"
)

func init() {
	const component = "catalog_sqlite_movie_label"
	store.RegisterAfterVersion(component, 1, "catalog", 1)
	store.Register(component, 1, "")
	store.RegisterDialect(component, 1, store.SQLite, "CREATE INDEX "+sqliteMovieLabelNameIndex+
		" ON catalog_titles("+sqliteMovieLabelName("collection_name")+") WHERE type='movie' AND adult=0;")
}

// Use SQLite's built-in folding in the index. Unicode names share a NULL
// range and are matched with FoldInSQL at read time, keeping the schema
// writable by SQLite clients that have no unicode_lower function.
func sqliteMovieLabelName(column string) string {
	trimmed := "TRIM(" + column + ")"
	return "CASE WHEN " + trimmed + " GLOB '" + store.SQLiteNonASCIIGlob + "' THEN NULL ELSE LOWER(" + trimmed + ") END"
}

func (c *Catalog) useSQLiteLabelledMoviePage(ctx context.Context, q core.BrowseQuery) bool {
	f := q.Filter
	return store.DialectOf(c.db) == store.SQLite && f.Type == core.TypeMovie && len(f.IncludeCollectionNames) > 0 &&
		f.IncludeKeys == nil && f.CollectionMembers == 0 && !ownedLibrarySource(f) && !hasRestrictedCatalogueSources(f.CatalogueSources) &&
		!f.LocalOnly && !f.LocalFileAdded && f.Topic == "" && q.AfterKey == 0 && !q.SortLastViewed &&
		q.Sort != core.SortUpdated && len(q.SortTerms) == 0 && q.ListRows == nil &&
		!(q.NoTotal && q.CheapTotal) && !core.BoundedItemTotals(ctx)
}

type sqliteLabelledMovies struct {
	with, from, where string
	args              []any
}

// Find candidate keys from the live grants before visiting rank or applying
// the remaining browse predicates.
func (c *Catalog) sqliteMovieLabelScope(f core.Filter, where string, args []any, nowTS int64) sqliteLabelledMovies {
	ctes, labelArgs := c.sqliteMovieLabelPostings("movie_allow", f.IncludeCollectionNames)
	byShow := "CROSS JOIN catalog_titles t" + c.indexedBy(sqliteMovieLabelShowIndex) + " ON t.show_key=g.key WHERE +t.type='movie'"
	grants := `SELECT key FROM movie_allow_tags
		UNION SELECT t.key FROM movie_allow_tags g
		` + byShow
	if c.ownerCollectionLabels {
		// Owner collection membership uses the title key only if it has no
		// show key. Tags can match either key regardless.
		grants += `
		UNION SELECT t.key FROM movie_allow_members g
			CROSS JOIN catalog_titles t NOT INDEXED ON t.key=g.key WHERE t.type='movie' AND t.show_key=0
		UNION SELECT t.key FROM movie_allow_members g
			` + byShow + " AND g.key<>0"
	}

	var denyArgs []any
	if len(f.ExcludeCollectionNames) > 0 {
		deny, bind := c.sqliteMovieLabelPostings("movie_deny", f.ExcludeCollectionNames)
		ctes += ", " + deny
		labelArgs = append(labelArgs, bind...)
		match, bind := store.FoldInSQL(store.SQLite, "TRIM(t.collection_name)", foldedMovieLabels(f.ExcludeCollectionNames))
		denyArgs = bind
		where += " AND (NOT (" + match + ") OR TRIM(t.collection_name)='')" +
			" AND t.key NOT IN (SELECT key FROM movie_deny_tags)" +
			" AND t.show_key NOT IN (SELECT key FROM movie_deny_tags)"
		if c.ownerCollectionLabels {
			where += " AND (CASE WHEN t.show_key<>0 THEN t.show_key ELSE t.key END) NOT IN (SELECT key FROM movie_deny_members)"
		}
	}

	// Narrow name reads with the bounds already required by browseConditions.
	bounds := "t.type='movie' AND t.adult=0"
	var boundArgs []any
	if f.KnownAddedDate {
		bounds += " AND t.release_known=1 AND t.released_ts<=?"
		boundArgs = append(boundArgs, nowTS)
	}
	if level := contentrating.EnforceLevelOf(f.MaxContentRating); level != contentrating.Unrated {
		bounds += " AND t.content_rating_rank>0 AND t.content_rating_rank<=?"
		boundArgs = append(boundArgs, int(level))
	}
	// Keep the name seek even when statistics make a broad release or
	// rating index look cheaper to SQLite.
	names, nameArgs := sqliteMovieLabelKeys(f.IncludeCollectionNames, c.indexedBy(sqliteMovieLabelNameIndex), bounds, boundArgs)
	ctes += ", labelled_movies AS MATERIALIZED (" + grants + " UNION " + names + ")"
	labelArgs = append(labelArgs, nameArgs...)
	labelArgs = append(labelArgs, args...)
	labelArgs = append(labelArgs, denyArgs...)
	return sqliteLabelledMovies{
		with:  "WITH " + ctes,
		from:  " FROM labelled_movies candidate CROSS JOIN catalog_titles t NOT INDEXED ON t.key=candidate.key",
		where: " WHERE " + where,
		args:  labelArgs,
	}
}

func sqliteMovieLabelKeys(labels []string, hint, bounds string, boundArgs []any) (string, []any) {
	var ascii, unicode []string
	for _, label := range foldedMovieLabels(labels) {
		if store.IsASCII(label) {
			ascii = append(ascii, label)
		} else {
			unicode = append(unicode, label)
		}
	}
	foldedName := "(" + sqliteMovieLabelName("t.collection_name") + ")"
	titles := "catalog_titles t" + hint + " WHERE " + bounds + " AND "
	var reads []string
	var args []any
	if len(ascii) > 0 {
		reads = append(reads, "SELECT t.key FROM "+titles+foldedName+" IN ("+placeholders(len(ascii))+")")
		args = append(args, boundArgs...)
		for _, label := range ascii {
			args = append(args, label)
		}
	}
	if len(unicode) > 0 {
		match, bind := store.FoldInSQL(store.SQLite, "TRIM(t.collection_name)", unicode)
		reads = append(reads, "SELECT t.key FROM "+titles+foldedName+" IS NULL AND "+match)
		args = append(args, boundArgs...)
		args = append(args, bind...)
	}
	return strings.Join(reads, " UNION "), args
}

func foldedMovieLabels(labels []string) []string {
	folded := make([]string, len(labels))
	for i, label := range labels {
		folded[i] = strings.ToLower(strings.TrimSpace(label))
	}
	return folded
}

func (c *Catalog) sqliteMovieLabelPostings(prefix string, labels []string) (string, []any) {
	folded := foldedMovieLabels(labels)
	ctes := prefix + "_tags AS MATERIALIZED (SELECT DISTINCT key FROM catalog_owner_tags" +
		c.indexedBy(sqliteMovieLabelTagIndex) + " WHERE tag IN (" + placeholders(len(folded)) + "))"
	args := make([]any, 0, len(folded)*2)
	for _, label := range folded {
		args = append(args, label)
	}
	if c.ownerCollectionLabels {
		match, bind := store.FoldInSQL(store.SQLite, "TRIM(json_extract(cs.spec_json, '$.name'))", folded)
		ctes += ", " + prefix + `_members AS MATERIALIZED (
			SELECT DISTINCT cm.key FROM collections_specs cs
			CROSS JOIN collections_members cm ON cm.spec_id=cs.id
			WHERE cs.owner_user_id=0 AND cs.builtin=0 AND ` + match + ` AND cm.shared=1
		)`
		args = append(args, bind...)
	}
	return ctes, args
}

func (s sqliteLabelledMovies) count(ctx context.Context, db store.Querier) (int, error) {
	return readSQLiteMovieLabels(s.with+" SELECT COUNT(*)"+s.from+s.where, func(query string) (int, error) {
		var count int
		err := store.ScanRead(ctx, db, query, s.args, &count)
		return count, err
	})
}

// An online migration or tier swap can leave a named index temporarily
// unavailable. Retry the same read with just the missing hint removed.
func readSQLiteMovieLabels[T any](query string, read func(string) (T, error)) (T, error) {
	for {
		result, err := read(query)
		if err == nil {
			return result, nil
		}
		_, missing, _ := strings.Cut(err.Error(), "no such index: ")
		index, _, _ := strings.Cut(missing, " ")
		switch index {
		case sqliteMovieLabelNameIndex, sqliteMovieLabelShowIndex, sqliteMovieLabelTagIndex:
			hint := " INDEXED BY " + index + " "
			if strings.Contains(query, hint) {
				query = strings.ReplaceAll(query, hint, " ")
				continue
			}
		}
		return result, err
	}
}

func (c *Catalog) sqliteMovieLabelPageSQL(s sqliteLabelledMovies, q core.BrowseQuery, cfg config.Catalog) string {
	selectKeys := "SELECT t.key AS page_key"
	order := browseOrder(q) + browseKeyOrder("t", q)
	outerOrder := order
	if c.canRankPage(q, core.TypeMovie) {
		// Preserve the live copy's stored rank and guards. Keep the key
		// lookup as the rank access path even when the type index is present.
		s.from += " CROSS JOIN catalog_rank r ON r.key=t.key"
		s.where += " AND +r.type='movie' AND +r.adult=0"
		if !cfg.ShowUpcomingMovies || q.Filter.RuleVisibility != "" {
			s.where += " AND +r.browsable=1"
		}
		dir := " ASC"
		if q.Sort == core.SortPopularity && !q.Desc {
			dir = " DESC"
		}
		selectKeys += ", r.rk AS page_rank"
		order = "r.rk" + dir + ", t.key ASC"
		outerOrder = "p.page_rank" + dir + ", p.page_key ASC"
	}
	return s.with + ", page AS (" + selectKeys + s.from + s.where + " ORDER BY " + order + " LIMIT ? OFFSET ?)" +
		" SELECT " + prefixedCols("t") + " FROM page p CROSS JOIN catalog_titles t ON t.key=p.page_key ORDER BY " + outerOrder
}
