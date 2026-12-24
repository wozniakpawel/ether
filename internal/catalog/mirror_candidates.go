package catalog

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "catalog_snapshot_candidates"
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, `
CREATE INDEX catalog_genres_snapshot_fold ON catalog_genres(LOWER(genre),key);
`)
	// PostgreSQL: catalog_genres_snapshot_fold is the same index as catalog_genres_folded_key; every write
	// to the table kept both. PostgreSQL takes no index hints, so it goes,
	// concurrently and after the server listens on a populated database.
	store.RegisterPostgresIndexDrop(component, 2, "catalog_genres_snapshot_fold")
}

// SnapshotCandidates reads one type's bounded window from the same browsable
// set and with the same facts as SnapshotAt. Release and availability policy
// are left to the collection evaluator.
func (m *Mirror) SnapshotCandidates(ctx context.Context, typ core.MediaType, order core.SortOrder, desc bool, limit int, now time.Time, genres []string, yearFrom, yearTo int) ([]MirrorItem, error) {
	table, column := "catalog_titles", "key"
	switch order {
	case core.SortPopularity:
		table, column, desc = "catalog_rank", "rk", !desc
	case core.SortTitle:
		column = "sort_title"
	case core.SortRating:
		column = "(" + weightedRatingSQL("") + ")"
	case core.SortReleased:
		column = "released_ts"
	case core.SortAdded:
		column = "released_ts"
		if typ == core.TypeShow {
			column = "show_added_ts"
		}
	case core.SortDuration:
		column = "runtime_sec"
	}
	dir := " ASC"
	if desc {
		dir = " DESC"
	}
	const where = " WHERE type=? AND browsable=1 AND adult=0"
	orderBy := column + dir
	if table == "catalog_rank" || column == "sort_title" {
		// The backing indexes carry the key after the sort value.
		orderBy += ",key" + dir
	}
	keys, err := m.snapshotCandidateKeys(ctx, "SELECT key FROM "+table+where+" ORDER BY "+orderBy+" LIMIT ?", typ, limit)
	if err != nil {
		return nil, err
	}
	// The rank can lag the mirror or have no rows during initialization.
	// Supplement a short page using the snapshot's source of truth, with
	// an indexed title window even when the full snapshot is cold.
	complete := len(keys) < limit
	if table == "catalog_rank" && len(keys) < limit {
		fallback, err := m.snapshotCandidateKeys(ctx, "SELECT key FROM catalog_titles"+where+" ORDER BY sort_title,key LIMIT ?", typ, limit)
		if err != nil {
			return nil, err
		}
		complete = len(fallback) < limit
		if complete {
			keys = fallback
		} else {
			keys = append(keys, fallback...)
		}
	}

	// Seed sparse genre/year searches from their own indexes too. Each probe
	// is capped before hydration; the evaluator still checks the full rules.
	if !complete {
		for _, genre := range genres {
			matches, err := m.snapshotCandidateKeys(ctx,
				"SELECT key FROM catalog_genres WHERE LOWER(genre)=? ORDER BY key LIMIT ?", genre, limit)
			if err != nil {
				return nil, err
			}
			keys = append(keys, matches...)
		}
	}
	if !complete && (yearFrom != 0 || yearTo != 0) {
		matches, err := m.snapshotCandidateKeys(ctx, "SELECT key FROM catalog_titles"+where+
			" AND year BETWEEN ? AND ? ORDER BY year DESC LIMIT ?", typ, yearFrom, yearTo, limit)
		if err != nil {
			return nil, err
		}
		keys = append(keys, matches...)
	}

	seen := make(map[core.RatingKey]bool, len(keys))
	args := make([]any, 0, len(keys))
	for _, key := range keys {
		if !seen[key] {
			seen[key] = true
			args = append(args, key)
		}
	}
	var items []*MirrorItem
	const chunk = 400
	for start := 0; start < len(args); start += chunk {
		end := min(start+chunk, len(args))
		part := append(args[start:end:end], typ)
		predicate := " AND t.key IN (" + placeholders(end-start) + ") AND t.type=?"
		byKey := make(map[core.RatingKey]*MirrorItem, end-start)
		if err := m.snapshotRows(ctx, predicate, part, &items, byKey, true); err != nil {
			return nil, err
		}
	}
	titles := make([]core.Title, len(items))
	for i, item := range items {
		titles[i] = item.Title
	}
	if err := applyAirAddedTimes(ctx, m.db, titles, now); err != nil {
		return nil, err
	}
	out := make([]MirrorItem, len(items))
	for i, item := range items {
		item.Title.AddedAt = titles[i].AddedAt
		out[i] = *item
	}
	return out, nil
}

func (m *Mirror) snapshotCandidateKeys(ctx context.Context, query string, args ...any) ([]core.RatingKey, error) {
	rows, err := m.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}
