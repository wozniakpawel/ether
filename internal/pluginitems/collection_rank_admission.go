package pluginitems

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

type collectionRankFilter struct {
	viewer           int64
	cap, floor       int
	hasCap, hasFloor bool
	watched          *bool
	plan             *browseQueryPlan
	dialect          store.Dialect
}

func rankedCollectionFilter(ctx context.Context, q BrowseQuery) (collectionRankFilter, bool) {
	var f collectionRankFilter
	if q.TitleFilter != nil || q.ProjectedVisibility != "" || q.ParentRef != "" || q.Hidden || q.PersonID > 0 || len(q.ExcludeKeys) > 0 || q.ReleaseFrom != nil ||
		hasActiveFacets(q.Facets) || hasActiveFacets(q.AllFacets) || hasActiveFacets(q.ExcludeFacets) ||
		hasActiveAnyGroups(q.AnyGroups) || len(q.Empty) > 0 || hasActiveExcludeQuery(q.ExcludeQuery) {
		return f, false
	}
	a, aok := q.Policy.PluginOnlyScoreFloor()
	b, bok := q.ScopePolicy.PluginOnlyScoreFloor()
	c, cok := q.TabPolicy.PluginOnlyScoreFloor()
	floor := max(a, b, c)
	if !aok || !bok || !cok || math.Trunc(floor) != floor {
		return f, false
	}
	f.floor, f.hasFloor = int(floor), floor > 0
	f.cap, f.hasCap = int(contentrating.EnforceLevelOf(q.MaxContentRating)), q.MaxContentRating != ""
	f.watched, f.viewer = q.Watched, q.ViewerID
	if f.viewer <= 0 {
		f.viewer = core.CatalogViewerID(ctx)
	}
	return f, true
}

func (f collectionRankFilter) restricted() bool {
	return f.hasCap || f.hasFloor || f.watched != nil
}

func (f collectionRankFilter) ratingSQL(alias string) (string, []any) {
	var where string
	var args []any
	if f.hasCap {
		where += " AND " + alias + "rating_level>0 AND " + alias + "rating_level<=?"
		args = append(args, f.cap)
	}
	if f.hasFloor {
		where += " AND " + alias + "score_band>=?"
		args = append(args, f.floor)
	}
	return where, args
}

func (f collectionRankFilter) rowSQL() (string, []any) {
	where, args := f.ratingSQL("")
	if f.watched == nil {
		return where, args
	}
	if f.viewer <= 0 {
		if *f.watched {
			where += " AND 0=1"
		}
		return where, args
	}
	exists := "EXISTS"
	if !*f.watched {
		exists = "NOT EXISTS"
	}
	return where + " AND " + exists + "(SELECT 1 FROM (" + state.CompletedWatchRowsSQL + ") w WHERE w.user_id=? AND w.rating_key=plugin_collection_rank_rows.rating_key LIMIT 1 OFFSET 0)", append(args, f.viewer)
}

type collectionRankBucketSizeRow struct {
	prefix      string
	size, split int
}

func (f collectionRankFilter) buckets(ctx context.Context, tx *sql.Tx, group []any, parent, dir string) ([]collectionRankBucketSizeRow, error) {
	cols := "b.prefix,b.total,b.split"
	where := "b.collection_id=? AND b.library_id=? AND b.scope=? AND b.ordering=? AND b.parent=?"
	var args []any
	if f.plan == nil && f.restricted() {
		condition, ratingArgs := f.ratingSQL("a.")
		var user string
		switch {
		case f.watched == nil || f.viewer <= 0 && !*f.watched:
			user = "AND a.user_id=0"
		case f.viewer <= 0:
			user = "AND 0=1"
		case *f.watched:
			user = "AND a.user_id=?"
			args = append(args, f.viewer)
		default:
			user = "AND a.user_id IN (0,?)"
			args = append(args, f.viewer)
		}
		size := "a.total"
		if f.watched != nil && !*f.watched && f.viewer > 0 {
			size = "CASE WHEN a.user_id=0 THEN a.total ELSE -a.total END"
		}
		cols = "b.prefix,COALESCE((SELECT SUM(" + size + ") FROM " + collectionAdmission +
			" a WHERE " + collectionRankMatch("a", "b") + " AND a.prefix=b.prefix " + user + condition + " LIMIT 1 OFFSET 0),0),b.split"
		args = append(args, ratingArgs...)
	}
	args = append(args, group...)
	args = append(args, parent)
	rows, err := tx.QueryContext(ctx, "SELECT "+cols+" FROM plugin_collection_rank_buckets b WHERE "+where+" ORDER BY b.prefix "+dir, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []collectionRankBucketSizeRow
	for rows.Next() {
		var b collectionRankBucketSizeRow
		if err := rows.Scan(&b.prefix, &b.size, &b.split); err != nil {
			return nil, err
		}
		result = append(result, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if f.plan != nil {
		for i := range result {
			b := &result[i]
			var err error
			b.size, err = f.countRange(ctx, tx, group, b.prefix, b.prefix+"~", "", "")
			if err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

func (f collectionRankFilter) count(ctx context.Context, tx *sql.Tx, group []any) (int, error) {
	if !f.restricted() && f.plan == nil {
		return collectionRankTotal(ctx, tx, group)
	}
	root, err := f.buckets(ctx, tx, group, "~", "ASC")
	if err != nil || len(root) == 0 {
		return 0, err
	}
	return root[0].size, nil
}

func (f collectionRankFilter) rangeSQL(group []any, lower, upper string) (string, []any) {
	args := append(append([]any(nil), group...), lower, upper)
	where := "k.collection_id=? AND k.library_id=? AND k.scope=? AND k.ordering=? AND k.sort_key>=? AND k.sort_key<?"
	from := "plugin_collection_rank_rows k"
	if f.plan == nil {
		pred, predArgs := f.rowSQL()
		// rowSQL's correlated probe needs the rank row alias.
		pred = strings.ReplaceAll(pred, "plugin_collection_rank_rows.rating_key", "k.rating_key")
		return " FROM " + from + " WHERE " + where + pred, append(args, predArgs...)
	}
	isPG := f.dialect == store.Postgres
	join := " CROSS JOIN plugin_collection_items r ON r.collection_id=k.collection_id AND r.item_ref=k.item_ref"
	if isPG {
		join = " CROSS JOIN LATERAL (SELECT * FROM plugin_collection_items WHERE collection_id=k.collection_id AND item_ref=k.item_ref LIMIT 1) r"
	}
	if driver := f.plan.collectionDriver; driver != nil {
		from = "(" + driver.cteSQL + ") chosen CROSS JOIN " + from
		where += " AND k.item_ref=chosen.item_ref"
		args = append(append([]any(nil), driver.cteArgs...), args...)
	}
	from = collectionEntryJoin(isPG, from+join)
	return " FROM " + from + " WHERE " + where + " AND r.live=1 AND " + f.plan.baseWhere, append(args, f.plan.baseArgs...)
}

func (f collectionRankFilter) countRange(ctx context.Context, tx *sql.Tx, group []any, lower, upper, op, key string) (int, error) {
	source, args := f.rangeSQL(group, lower, upper)
	if op != "" {
		source += " AND k.sort_key" + op + "?"
		args = append(args, key)
	}
	var total int
	err := tx.QueryRowContext(ctx, "SELECT COUNT(*)"+source, args...).Scan(&total)
	return total, err
}

func (f collectionRankFilter) position(ctx context.Context, tx *sql.Tx, group []any, desc bool, cur browseCursor, kind string) (int, bool, error) {
	if cur.ItemRef == "" {
		return 0, true, nil
	}
	var key string
	var value browseSortValue
	err := tx.QueryRowContext(ctx, `SELECT sort_key,v_text,v_int,v_real FROM plugin_collection_rank_rows WHERE `+collectionRankGroupWhere+` AND item_ref=?`,
		append(append([]any(nil), group...), cur.ItemRef)...).Scan(&key, &value.Str, &value.Int, &value.Float)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if cur.Phase == 1 || kind == "str" {
		if cur.StrVal != value.Str {
			return 0, false, nil
		}
	} else if kind == "int" || kind == "field" {
		if cur.IntVal != value.Int || kind == "field" && cur.FloatVal != value.Float {
			return 0, false, nil
		}
	} else if cur.FloatVal != value.Float {
		return 0, false, nil
	}
	dir, op := "ASC", "<="
	if desc {
		dir, op = "DESC", ">="
	}
	parent, rank := "~", 0
	for {
		buckets, err := f.buckets(ctx, tx, group, parent, dir)
		if err != nil {
			return 0, false, err
		}
		found := false
		for _, bucket := range buckets {
			if !strings.HasPrefix(key, bucket.prefix) {
				rank += bucket.size
				continue
			}
			found = true
			if bucket.split != 0 {
				parent = bucket.prefix
				break
			}
			within, err := f.countRange(ctx, tx, group, bucket.prefix, bucket.prefix+"~", op, key)
			return rank + within, err == nil, err
		}
		if !found {
			return 0, false, nil
		}
	}
}
