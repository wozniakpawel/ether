package catalog

import (
	"context"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// CountWatchlist counts the movies and shows on the viewer's watchlist that
// one of filters admits, without reading the titles. A saved title stays
// listed before it is released or browsable, so the catalogue rules are those
// of a direct lookup (VisibleForViewerContext).
//
// SQL cannot judge a saved title the catalogue does not hold, or one its rules
// deny but a downloaded copy may allow. Those keys are returned, at most limit,
// for the caller to check one by one.
func (c *Catalog) CountWatchlist(ctx context.Context, viewer *core.User, filters []core.Filter, unwatched bool, limit int) (map[core.MediaType]int, []core.RatingKey, error) {
	counts := map[core.MediaType]int{}
	if viewer == nil || len(filters) == 0 {
		return counts, nil, nil
	}
	ctx = core.WithCatalogViewer(ctx, viewer)
	var admitted []string
	var args []any
	for _, f := range filters {
		where, bind, err := c.savedTitleWhere(ctx, viewer, f)
		if err != nil {
			return nil, nil, err
		}
		admitted = append(admitted, "("+where+")")
		args = append(args, bind...)
	}
	policy := "(t.adult=0 AND (" + strings.Join(admitted, " OR ") + "))"
	const saved = "(SELECT DISTINCT item_key FROM watchlist_items WHERE user_id=?) w"

	where, bind := policy, append([]any{viewer.ID}, args...)
	if unwatched {
		clause, values := c.watchedPredicateSQL("t", 0, "", viewer.ID, false)
		where, bind = where+" AND "+clause, append(bind, values...)
	}
	rows, err := c.db.QueryContext(ctx, "SELECT t.type,COUNT(*) FROM "+saved+c.orderedJoin()+"catalog_titles t ON t.key=w.item_key WHERE "+where+" GROUP BY t.type", bind...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var typ core.MediaType
		var n int
		if err := rows.Scan(&typ, &n); err != nil {
			return nil, nil, err
		}
		counts[typ] = n
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, nil, err
	}

	downloaded := "EXISTS " + c.arrDownloadMatchSQL("") + " OR " + localLibraryMatchSQL("")
	undecided, err := store.QueryRead(ctx, c.db, "SELECT w.item_key FROM "+saved+" LEFT JOIN catalog_titles t ON t.key=w.item_key"+
		" WHERE t.key IS NULL OR t.type NOT IN ('movie','show') OR (CASE WHEN "+policy+" THEN 0 ELSE 1 END=1 AND ("+downloaded+")) ORDER BY w.item_key LIMIT ?",
		append(append([]any{viewer.ID}, args...), limit)...)
	if err != nil {
		return nil, nil, err
	}
	defer undecided.Close()
	var keys []core.RatingKey
	for undecided.Next() {
		var key core.RatingKey
		if err := undecided.Scan(&key); err != nil {
			return nil, nil, err
		}
		keys = append(keys, key)
	}
	return counts, keys, undecided.Err()
}

// savedTitleWhere is f and VisibleForViewerContext's catalogue rules as SQL
// over catalog_titles t.
func (c *Catalog) savedTitleWhere(ctx context.Context, viewer *core.User, f core.Filter) (string, []any, error) {
	f = c.viewerPaging(ctx, f)
	cfg, now := c.config(), c.now()
	where, args, err := c.browseWhereForCandidates(ctx, f, true, browseAllTiers, cfg, now.Unix(), false, true)
	if err != nil {
		return "", nil, err
	}
	conds := []string{where}
	// Direct lookup keeps titles hidden only from browsing, as search does.
	f.SearchVisibility, f.SearchRestricted = true, userRestricted(viewer)
	rules, ruleArgs := c.browseViewerRulesMode(ctx, f, true)
	conds, args = append(conds, rules...), append(args, ruleArgs...)
	if cfg.ReleaseMode == config.ModeDigital {
		gate, gateArgs := homeReleaseSQL("t", now, cfg.HomeReleaseOffsetDays)
		if cfg.ShowUpcomingMovies {
			gate = "(t.type='movie' AND t.release_known=1 AND t.released_ts>?) OR " + gate
			gateArgs = append([]any{now.Unix()}, gateArgs...)
		}
		conds, args = append(conds, "("+gate+")"), append(args, gateArgs...)
	}
	return strings.Join(conds, " AND "), args, nil
}
