package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ErrSeekUnavailable reports that a seek's title is gone from the page's
// order (deleted, hidden or filtered out); the caller pages by offset.
var ErrSeekUnavailable = core.ErrSeekUnavailable

// seekableBrowse is core.BrowseSeekable.
func seekableBrowse(q core.BrowseQuery) bool { return core.BrowseSeekable(q) }

// seekColumn is the column Browse orders q by.
func seekColumn(q core.BrowseQuery) string {
	return browseSortColumn("t", q.Filter.Type, q.Sort)
}

// seekPage reads the page that starts offset rows after AfterKey in the
// sort order, without visiting the rows before it: the rest of AfterKey's
// tie (same sort value, larger key) and then the rows past its value, each
// an index range of the sort column.
func (c *Catalog) seekPage(ctx context.Context, q core.BrowseQuery, where string, args []any, offset, limit int, rareStudiosResolved bool) ([]core.Title, error) {
	col := seekColumn(q)
	var value any
	err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), `SELECT `+col+` FROM catalog_titles t WHERE t.key=? AND `+where, append([]any{int64(q.AfterKey)}, args...), &value)
	if errors.Is(err, sql.ErrNoRows) || err == nil && value == nil {
		return nil, ErrSeekUnavailable
	}
	if err != nil {
		return nil, err
	}
	dir := "ASC"
	if q.Desc {
		dir = "DESC"
	}
	order := col + " " + dir + ", t.key ASC"
	if q.Sort == core.SortTitle {
		where = c.genreProbe(where, q.Filter)
		if !rareStudiosResolved {
			where, _ = c.studioProbe(ctx, where, q.Filter)
		}
	}
	want := offset + limit
	ranges := []seekRange{{pred: " AND " + col + "=? AND t.key>?", args: []any{value, int64(q.AfterKey)}}}
	if q.Desc {
		ranges = append(ranges, belowValue(q, col, value)...)
	} else {
		ranges = append(ranges, seekRange{pred: " AND " + col + ">?", args: []any{value}})
	}
	if q.Sort == core.SortReleased {
		return c.releasePage(ctx, q, "t", where, args, []any{value}, offset, limit)
	}
	if years, ok := pageYears(q.Filter); ok && q.Sort == core.SortTitle && walkableFilter(q.Filter) && want <= mergedPageMax {
		// A year range has no index in title order; each year's does.
		keys, err := c.seekYearKeys(ctx, q, where, args, years, ranges, offset, limit)
		if err != nil {
			return nil, err
		}
		items, err := c.titlesInKeyOrder(ctx, keys)
		if items == nil && err == nil {
			items = []core.Title{}
		}
		return items, err
	}
	indexHint := c.browseIndexHint(q.Filter)
	if indexHint == "" && q.Filter.IncludeKeys == nil {
		switch q.Sort {
		case core.SortYear, core.SortRating, core.SortDuration, core.SortUpdated:
			indexHint = c.indexedBy(plexClientCoverIndex(q))
		}
	}
	if q.Sort == core.SortUpdated && q.Filter.UpdatedAfter == 0 {
		where += " AND t.fetched_at>=0"
	}
	var items []core.Title
	for _, r := range ranges {
		if len(items) >= want {
			break
		}
		pageOrder := order
		if q.Sort == core.SortRating && strings.HasPrefix(r.pred, " AND "+col+"=") {
			// All have the same value. SQLite sees that of a column, but not of the
			// weighted rating, and would read and sort every title that has it.
			pageOrder = "t.key ASC"
		}
		page, err := c.queryPagedTitles(ctx, `SELECT `+prefixedCols("t")+` FROM catalog_titles t`+indexHint+` WHERE `+where+r.pred+` ORDER BY `+pageOrder+` LIMIT ?`, append(append(append([]any{}, args...), r.args...), want-len(items))...)
		if err != nil {
			return nil, err
		}
		items = append(items, page...)
	}
	if offset >= len(items) {
		return []core.Title{}, nil
	}
	items = items[offset:min(want, len(items))]
	if q.Sort == core.SortAdded {
		if err := c.applyAirAddedTimes(ctx, items, c.now()); err != nil {
			return nil, err
		}
	}
	return items, nil
}

// Keep both page boundaries because some callers request one lookahead row.
func (c *Catalog) rememberClientBrowseEnd(prefix string, offset int, items []core.Title, gen uint64, minute int64) {
	if prefix == "" || len(items) == 0 || c.writeGen.Load() != gen {
		return
	}
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	for n := max(1, len(items)-1); n <= len(items); n++ {
		last := core.Title{Key: items[n-1].Key}
		c.browseCache.Add(prefix+strconv.Itoa(offset+n), cachedBrowse{
			page: core.Page{Items: []core.Title{last}}, gen: gen, minute: minute, at: time.Now(),
		})
	}
}

type seekRange struct {
	pred string
	args []any
}

// seekYearKeys is seekPage's keys for a title-sorted page over a few
// years: each year's rows past AfterKey, from its (year, sort_title)
// index range, merged.
func (c *Catalog) seekYearKeys(ctx context.Context, q core.BrowseQuery, where string, args []any, years []int, ranges []seekRange, offset, limit int) ([]core.RatingKey, error) {
	dir := "ASC"
	if q.Desc {
		dir = "DESC"
	}
	want := offset + limit
	var all []sortedKey
	for _, y := range years {
		n := 0
		for _, r := range ranges {
			if n >= want {
				break
			}
			got, err := c.sortedKeys(ctx, `SELECT t.key, t.sort_title FROM catalog_titles t WHERE `+where+` AND t.year=?`+r.pred+` ORDER BY t.sort_title `+dir+`, t.key ASC LIMIT ?`, append(append(append(append([]any{}, args...), y), r.args...), want-n)...)
			if err != nil {
				return nil, err
			}
			n += len(got)
			all = append(all, got...)
		}
	}
	return mergedPage(all, q.Desc, offset, limit), nil
}

// CountWatched counts the titles matching f that userID has played, driven
// from the viewer's watch rows: its cost follows the viewer's history, not
// the library. For shows, a show counts as watched only when all of its aired
// regular episodes are watched (matching Browse).
func (c *Catalog) CountWatched(ctx context.Context, f core.Filter, userID int64) (int, error) {
	f = c.viewerPaging(ctx, f)
	where, args, err := c.browseWhere(ctx, f)
	if err != nil {
		return 0, err
	}
	var n int
	if f.Type == core.TypeMovie {
		err = store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), `SELECT COUNT(*) FROM state_watch w CROSS JOIN catalog_titles t`+c.ratingKeyPageHint()+` WHERE w.user_id=? AND w.view_count>0 AND t.key=w.rating_key AND `+where, append([]any{userID}, args...), &n)
		return n, err
	}
	wSQL, wArgs := c.watchedKeysForTypeSQL(f.Type, userID)
	err = store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), `SELECT COUNT(*) FROM catalog_titles t WHERE t.key IN (`+wSQL+`) AND `+where, append(wArgs, args...), &n)
	return n, err
}
