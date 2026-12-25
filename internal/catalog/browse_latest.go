package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "catalog_latest_movie_label"
	store.RegisterAfterVersion(component, 1, "catalog", 20)
	store.Register(component, 1, "")
	store.RegisterDialect(component, 1, store.Postgres, `
CREATE INDEX catalog_titles_latest_movie_label ON catalog_titles(LOWER(BTRIM(collection_name)), released_ts DESC, key)
WHERE type='movie' AND adult=0 AND release_known=1;
`)
}

func (c *Catalog) usePostgresEmbyMovieLatest(ctx context.Context, q core.BrowseQuery) bool {
	f := q.Filter
	return core.EmbyUserLatest(ctx) && store.DialectOf(c.db) == store.Postgres &&
		f.Type == core.TypeMovie && f.KnownAddedDate && len(f.IncludeCollectionNames) > 0 &&
		f.IncludeKeys == nil && f.CollectionMembers == 0 && len(f.CatalogueSources) == 0 && !f.LocalOnly && !f.LocalFileAdded &&
		q.NoTotal && !q.CheapTotal && q.Sort == core.SortAdded && q.Desc &&
		q.AfterKey == 0 && !q.SortLastViewed && len(q.SecondarySorts) == 0 && len(q.SortTerms) == 0
}

// Resolve the permitted movie sources from live labels. A name and a grant
// can describe the same title, so callers must union their keys before paging.
func (c *Catalog) postgresMovieLabelSources(labels []string) (string, []any) {
	allow := sharefilter.PostgresBrowseLabelSQL(labels, false, c.ownerCollectionLabels)
	inherited := "SELECT key FROM " + allow.TagKeys
	grants := inherited
	if allow.MemberKeys != "" {
		// Collection grants apply to show_key when present, otherwise key.
		// An owner tag can match either key, even when both are set.
		inherited += " UNION SELECT key FROM " + allow.MemberKeys + " WHERE key<>0"
		grants += ` UNION
			SELECT movie.key FROM ` + allow.MemberKeys + ` g
			CROSS JOIN LATERAL (SELECT key FROM catalog_titles
				WHERE key=g.key AND show_key=0 AND type='movie' OFFSET 0) movie`
	}
	// Zero means no parent. State the positive parent range explicitly so
	// PostgreSQL can exclude that dominant value when costing a grant whose
	// key is supplied by the outer query.
	grants += ` UNION
		SELECT movie.key FROM (` + inherited + `) g
		CROSS JOIN LATERAL (SELECT key FROM catalog_titles
			WHERE show_key>0 AND show_key=g.key AND type='movie' OFFSET 0) movie`

	nameValues := strings.Repeat("(CAST(? AS TEXT)),", len(labels)-1) + "(CAST(? AS TEXT))"
	query := `WITH ` + allow.CTEs + `, latest_names AS (
		SELECT name FROM (VALUES ` + nameValues + `) labels(name)
	), latest_grants AS (
		` + grants + `
	)`
	bind := allow.CTEArgs
	for _, label := range labels {
		bind = append(bind, strings.ToLower(strings.TrimSpace(label)))
	}
	return query, bind
}

// Resolve matching names through the same partial index as Latest, including
// dates before 1970. Only use this for listings that require a known release.
// All remaining browse and viewer restrictions apply to the resulting keys.
func (c *Catalog) postgresReleasedMovieKeys(labels []string) (string, []any) {
	sources, bind := c.postgresMovieLabelSources(labels)
	return sources + `, recent_labelled AS MATERIALIZED (
		SELECT hit.key FROM latest_names n
		CROSS JOIN LATERAL (
			SELECT t.key FROM catalog_titles t
			WHERE t.type='movie' AND t.adult=0 AND t.release_known=1
			AND LOWER(BTRIM(t.collection_name))=n.name OFFSET 0
		) hit
		UNION SELECT key FROM latest_grants
	)`, bind
}

// Start the restricted page at the allowed names and live grant keys. Joining
// grants onto an ordered walk over all movies can exhaust the whole library
// looking for a short page.
func (c *Catalog) postgresEmbyMovieLatest(labels []string, where string, args []any, offset, limit int) (string, []any) {
	sources, bind := c.postgresMovieLabelSources(labels)
	// A name can contribute at most offset+limit rows to the global page:
	// all better rows in its own window are already distinct by title key.
	query := sources + `, page AS (
		SELECT key, released_ts FROM (
			SELECT hit.key, hit.released_ts FROM latest_names n
			CROSS JOIN LATERAL (
				SELECT t.key, t.released_ts FROM catalog_titles t
				WHERE t.type='movie' AND t.adult=0 AND t.release_known=1
				AND LOWER(BTRIM(t.collection_name))=n.name AND ` + where + `
				ORDER BY t.released_ts DESC, t.key ASC LIMIT ?
			) hit
			UNION
			SELECT hit.key, hit.released_ts FROM latest_grants g
			CROSS JOIN LATERAL (
				SELECT t.key, t.released_ts FROM catalog_titles t
				WHERE t.key=g.key AND ` + where + ` OFFSET 0
			) hit
		) candidates
		ORDER BY released_ts DESC, key ASC LIMIT ? OFFSET ?
	)
	SELECT ` + prefixedCols("t") + ` FROM page p
	CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=p.key OFFSET 0) t
	ORDER BY p.released_ts DESC, p.key ASC`
	bind = append(bind, args...)
	bind = append(bind, offset+limit)
	bind = append(bind, args...)
	return query, append(bind, limit, offset)
}
