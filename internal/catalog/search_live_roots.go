package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (c *Catalog) liveSearchRoots(ctx context.Context, query string, types []core.MediaType, filters []core.Filter) ([]core.Title, error) {
	const limit = core.SearchProviderLimit
	movie := slices.Contains(types, core.TypeMovie)
	show := slices.Contains(types, core.TypeShow)
	if !movie && !show {
		return nil, nil
	}
	sq := parseSearchQuery(query)
	tail, tailScores := c.searchTail(sq, movie, show, limit)
	out := make([]core.Title, 0, len(tail))
	for _, entry := range tail {
		row := entry.Title
		if !entry.DateUnknown && !row.IsReleased(c.now()) {
			continue
		}
		row.SearchScore, row.SearchOutside = outsideScore(tailScores[row.Key]), true
		out = append(out, row)
	}
	var rows []core.Title
	language := c.config().Language
	if core.SearchLocalOnly(ctx) && core.WantsSearchOffers(ctx) && !core.IsShortSearch(query) {
		c.collectTitleSearchOffers(ctx, query, language, movie, show, c.TMDBConfigured())
	}
	if !core.IsShortSearch(query) && !core.SearchLocalOnly(ctx) {
		if c.TMDBConfigured() {
			key := fmt.Sprintf("indexed-tmdb-title:%t%t:%s:%q", movie, show, language, strings.ToLower(query))
			lookup := func(work context.Context) ([]core.Title, error) {
				return c.fetchTitleSearch(work, query, movie, show, limit, 1)
			}
			await := !tailAnswers(out, tailScores) && (core.ColdSearch(ctx) || !noReadWait(ctx))
			if await {
				local, err := c.hasExactStoredRoot(ctx, sq, types, filters)
				if err != nil {
					return nil, err
				}
				await = !local
			}
			if await {
				// When the response can wait and the tail has no confident
				// answer, use the same provider and digital-release checks
				// as the unindexed catalogue search.
				rows, _ = c.awaitExplicitTMDBSearch(ctx, key, lookup)
				checkCtx := withAwaitedProvider(core.WithoutLocalResponse(ctx))
				c.checkExactSearchMovieHomeRelease(checkCtx, sq, rows)
			} else {
				rows, _ = c.cachedExplicitTMDBSearch(ctx, key, 0, lookup)
			}
		}
		if sources := c.sourceSearches(movie, show); len(sources) > 0 {
			var sourceIDs []string
			for _, source := range sources {
				sourceIDs = append(sourceIDs, string(source.ID()))
			}
			key := fmt.Sprintf("indexed-live:%t%t:%s:%q:%s", movie, show, language, strings.ToLower(query), strings.Join(sourceIDs, "|"))
			found, _ := c.cachedExplicitTMDBSearch(ctx, key, 0, func(work context.Context) ([]core.Title, error) {
				return c.searchSourceRows(work, sources, core.MetadataSearch{Title: query, Language: language}, movie, show, limit), nil
			})
			rows = append(slices.Clone(rows), found...)
		}
	}
	rows = c.reloadSearchRows(ctx, rows)
	// Stored titles the query names in a language a viewer reads. The stored
	// index does not hold those names (title_text_search.go).
	translated, err := c.translatedSearchRoots(ctx, sq, movie, show, limit)
	if err != nil {
		return nil, err
	}
	keys := make([]core.RatingKey, 0, len(out)+len(rows)+len(translated))
	for _, group := range [][]core.Title{out, rows, translated} {
		for _, title := range group {
			keys = append(keys, title.Key)
		}
	}
	local, err := c.storedSearchLibraryKeys(ctx, keys)
	if err != nil {
		return nil, err
	}
	out = slices.DeleteFunc(out, func(title core.Title) bool { return local[title.Key] })
	tailAt := make(map[core.RatingKey]int, len(out))
	for i, title := range out {
		tailAt[title.Key] = i
	}
	remoteCount := 0
	for _, row := range rows {
		if row.Key == 0 || row.Adult || !row.IsReleased(c.now()) && !c.upcomingMovie(&row) {
			continue
		}
		row.SearchScore = scoreSearchText(sq, &row)
		if row.SearchScore == 0 {
			row.SearchScore = searchRemoteOnly + popularityPrior(row.Popularity, row.VoteCount)
		}
		if !local[row.Key] {
			row.SearchScore, row.SearchOutside = outsideScore(row.SearchScore), true
		}
		if at, fromTail := tailAt[row.Key]; fromTail {
			row.SearchScore = max(row.SearchScore, out[at].SearchScore)
			out[at] = row
		} else {
			out = append(out, row)
		}
		remoteCount++
		if remoteCount == limit {
			break
		}
	}
	at := make(map[core.RatingKey]int, len(out))
	for i, title := range out {
		at[title.Key] = i
	}
	for _, row := range translated {
		if !row.IsReleased(c.now()) && !c.upcomingMovie(&row) {
			continue
		}
		if !local[row.Key] {
			row.SearchScore, row.SearchOutside = outsideScore(row.SearchScore), true
		}
		if i, known := at[row.Key]; known {
			if row.SearchScore > out[i].SearchScore {
				out[i].SearchScore, out[i].SearchExactName = row.SearchScore, row.SearchExactName
			}
			continue
		}
		out = append(out, row)
	}
	return c.FilterVisibility(ctx, out), nil
}

// An admitted exact hit already answers the viewer's search. Use the same
// stored posting grain and admission predicates as the page so a hidden exact
// title cannot prevent discovery of an allowed provider result.
func (c *Catalog) hasExactStoredRoot(ctx context.Context, query searchQuery, types []core.MediaType, filters []core.Filter) (bool, error) {
	arms, err := c.storedPostingArms(ctx, query, types, core.ScopedSearch(ctx), true)
	if err != nil || len(arms) == 0 {
		return false, err
	}
	visible, args, err := c.searchRootAdmission(ctx, filters, "t.key")
	if err != nil {
		return false, err
	}
	source := c.renderStoredPostingRanks(ctx, arms, visible, args, 1, false)
	var exists bool
	db := c.metadataReader(ctx)
	err = db.QueryRowContext(ctx, store.PlanOnce(db, "SELECT EXISTS (SELECT 1 FROM ("+source.sql+") AS exact_hit)"), source.args...).Scan(&exists)
	return exists, err
}

// storedSearchLibraryKeys returns those of keys whose titles the library holds.
// This is bounded by the provider contributions. It avoids using the old
// heap lexicon's membership when ranking a live reply after a restart.
// A stored row alone does not put a title into the library: every title that a
// search or a list showed once is stored too, outside the browsable catalogue.
// It does when it is browsable, kept, or a member of a library of own files or
// one that somebody put it into by hand.
func (c *Catalog) storedSearchLibraryKeys(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	local, err := c.storedSearchKeys(ctx, keys, " AND ("+c.orPlaybackPin(ctx, "t", browsableTitlePredicate)+
		" OR EXISTS (SELECT 1 FROM libraries_catalogue_members m WHERE m.key=t.key AND (m.source_id LIKE 'local:%' OR m.source_id LIKE 'manual:%')))")
	if err != nil && ctx.Err() == nil {
		// Without an answer the search keeps the order it would have had.
		c.log.Warn("catalog: read which found titles the library holds", "err", err)
		return c.storedSearchKeys(ctx, keys, "")
	}
	return local, err
}

func (c *Catalog) storedSearchKeys(ctx context.Context, keys []core.RatingKey, held string) (map[core.RatingKey]bool, error) {
	where, args := c.keyMembership("t.key", false, keys)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), "SELECT t.key FROM catalog_titles t WHERE "+where+
		" AND t.adult=0 AND t.type IN ('movie','show') AND "+searchWithoutAlias("t.key")+held, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	local := make(map[core.RatingKey]bool, len(keys))
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		local[key] = true
	}
	return local, rows.Err()
}

// Local typeahead advertises providers without starting their lookups.
func (c *Catalog) collectTitleSearchOffers(ctx context.Context, query, language string, movie, show, tmdb bool) {
	if tmdb {
		core.CollectSearchOffer(ctx, core.SearchOffer{
			ID: "metadata:tmdb", Kind: "metadata", Label: "More from TMDB",
			Find: func(work context.Context) ([]core.Title, error) {
				titles, err := c.fetchTitleSearch(work, query, movie, show, core.SearchProviderLimit, 1)
				if err != nil {
					return nil, err
				}
				c.rememberListSummaries(titles)
				return c.FilterVisibility(work, titles), nil
			},
		})
	}
	for _, source := range c.sourceSearches(movie, show) {
		core.CollectSearchOffer(ctx, core.SearchOffer{
			ID: "metadata:" + string(source.ID()), Kind: "metadata", Label: "More from the catalogue",
			Find: func(work context.Context) ([]core.Title, error) {
				hits := c.searchSourceRows(work, []core.MetadataSource{source},
					core.MetadataSearch{Title: query, Language: language}, movie, show, 12)
				return c.FilterVisibility(work, hits), work.Err()
			},
		})
	}
}
