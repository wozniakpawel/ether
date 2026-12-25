package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/store"
)

const catchUpRatingSchema = `CREATE TABLE livetv_catchup_ratings (
	label TEXT PRIMARY KEY, level INTEGER NOT NULL
);`

const (
	catchUpRatingsComponent = "livetv_catchup_ratings"
	// catchUpRatingsBackfill records the certification labels of the guide a
	// server held before it had the table.
	catchUpRatingsBackfill = "livetv_catchup_ratings_backfill"
	// catchUpRatingsPostgresPage is how many programmes one chunk of the
	// backfill reads on PostgreSQL, where a chunk holds a transaction and no
	// writer. A SQLite chunk reads guideUpgradePage.
	catchUpRatingsPostgresPage = 5000
)

func init() {
	const component = catchUpRatingsComponent
	store.RegisterAfter(component, "livetv")
	store.Register(component, 1, catchUpRatingSchema)
	store.RegisterLocalTable(component)
	// The table is created at once, and a guide import records the labels of
	// what it writes. The labels of the guide a server already holds are
	// collected a page at a time after it listens, so an upgrade starts in
	// the same time whatever the size of the guide. Until the last page a
	// reader works out what the table may lack (catchUpRatingCaps).
	store.RegisterAfterVersion(catchUpRatingsBackfill, 1, component, 1)
	store.Register(catchUpRatingsBackfill, 1, "")
	store.RegisterSQLiteChunks(catchUpRatingsBackfill, 1, collectGuideRatingsSQLite)
	store.RegisterPostgresChunks(catchUpRatingsBackfill, 1, collectGuideRatingsPostgres)
	store.RegisterRestore(component, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		d := store.RestoreDialect(ctx)
		return func(ctx context.Context, tx *sql.Tx) error {
			return backfillCatchUpRatings(ctx, tx, d)
		}, nil
	})
}

func guideItemRating(d store.Dialect) string {
	if d == store.Postgres {
		return "(CAST(p.data AS json)->'item'->>'rating')"
	}
	return "json_extract(p.data,'$.item.rating')"
}

// collectGuideRatingsSQLite records the certification labels of the next
// page of programmes, in the order of their rowids.
//
// That order reaches every programme that needs it. A guide import records
// the labels of the programmes it reads from a guide, and the ones it keeps
// for catch-up keep their rowid.
func collectGuideRatingsSQLite(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	if cursor == "" {
		// SQLite runs the first chunk of a migration before the server
		// listens. It reads nothing.
		return "0", false, nil
	}
	after, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil {
		return cursor, false, err
	}
	last, more, err := guideUpgradePageEnd(ctx, tx, after)
	if err != nil {
		return cursor, false, err
	}
	rating := guideItemRating(store.SQLite)
	query, args := "SELECT DISTINCT "+rating+" FROM livetv_programmes p WHERE p.rowid>?", []any{after}
	if more {
		query, args = query+" AND p.rowid<=?", append(args, last)
	}
	if err := collectCatchUpRatings(ctx, tx, query+" AND "+rating+"<>''", args...); err != nil {
		return cursor, false, err
	}
	return strconv.FormatInt(last, 10), !more, nil
}

// guideRatingsCursor is the last programme a PostgreSQL chunk read.
type guideRatingsCursor struct {
	Source  string `json:"source"`
	Channel string `json:"channel"`
	Start   int64  `json:"start"`
}

// collectGuideRatingsPostgres records the certification labels of the next
// page of programmes, in the order of the primary key. PostgreSQL keeps a
// programme under its key for as long as it is stored, so the pages reach
// every programme the guide held; a programme written since had its label
// recorded by the import that wrote it.
func collectGuideRatingsPostgres(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	query := "SELECT p.source_id,p.channel_id,p.start_ms,COALESCE(" + guideItemRating(store.Postgres) + ",'') FROM livetv_programmes p"
	var last guideRatingsCursor
	var args []any
	if cursor != "" {
		if err := json.Unmarshal([]byte(cursor), &last); err != nil {
			return cursor, false, err
		}
		query += " WHERE (p.source_id,p.channel_id,p.start_ms)>(?,?,?)"
		args = append(args, last.Source, last.Channel, last.Start)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY p.source_id,p.channel_id,p.start_ms LIMIT ?", append(args, catchUpRatingsPostgresPage)...)
	if err != nil {
		return cursor, false, err
	}
	var labels []string
	read := 0
	for rows.Next() {
		var label string
		if err = rows.Scan(&last.Source, &last.Channel, &last.Start, &label); err != nil {
			break
		}
		read++
		if label != "" {
			labels = append(labels, label)
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return cursor, false, err
	}
	if err := writeCatchUpRatings(ctx, tx, labels); err != nil {
		return cursor, false, err
	}
	if read < catchUpRatingsPostgresPage {
		return cursor, true, nil
	}
	next, err := json.Marshal(last)
	return string(next), false, err
}

// catchUpRatingCaps is the condition that an airing passes every rating cap
// of a viewer, with its arguments. It is empty when no cap is set.
//
// An airing with no certification inherits the policy of the channel already
// admitted into archive. A certification supplied by the guide takes
// precedence and can tighten that policy: it passes a cap when its stored
// level is known and no higher than the cap's.
//
// An upgraded server collects the labels of the guide it already held after
// it listens (catchUpRatingsBackfill). Until that is recorded the table may
// lack the label of such an airing, so the labels of the airings the page is
// chosen from are read (held) and the ones a cap admits go with the query.
// An airing written between the two reads passes all the same. An import
// stores the label of a programme it reads from a guide in the transaction
// that publishes it, and a programme it carries over keeps the label it had,
// which was read.
func (s *Service) catchUpRatingCaps(ctx context.Context, rating string, caps []string, held func() ([]string, error)) (string, []any, error) {
	var levels []int
	for _, cap := range caps {
		if strings.TrimSpace(cap) != "" {
			levels = append(levels, int(contentrating.EnforceLevelOf(cap)))
		}
	}
	if len(levels) == 0 {
		return "", nil, nil
	}
	collected, err := store.Applied(ctx, s.o.DB, catchUpRatingsBackfill, 1)
	if err != nil {
		return "", nil, err
	}
	var labels []string
	if !collected {
		if labels, err = held(); err != nil {
			return "", nil, err
		}
	}
	var condition strings.Builder
	var args []any
	for _, level := range levels {
		rated := "EXISTS (SELECT 1 FROM livetv_catchup_ratings r WHERE r.label=" + rating + " AND r.level>0 AND r.level<=?)"
		args = append(args, level)
		if !collected {
			// An empty list must still be an array for PostgreSQL.
			admitted := []string{}
			for _, label := range labels {
				if own := int(contentrating.EnforceLevelOf(label)); own > 0 && own <= level {
					admitted = append(admitted, label)
				}
			}
			body, err := json.Marshal(admitted)
			if err != nil {
				return "", nil, err
			}
			rated = "(" + rated + " OR " + rating + " IN (" + guideStringSet(s.o.DB) + "))"
			args = append(args, string(body))
		}
		condition.WriteString(" AND (COALESCE(" + rating + ",'')='' OR " + rated + ")")
	}
	return condition.String(), args, nil
}

// readGuideRatings returns the certification labels a query reads.
func (s *Service) readGuideRatings(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.o.DB), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var labels []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return nil, err
		}
		labels = append(labels, label)
	}
	return labels, rows.Err()
}

func backfillCatchUpRatings(ctx context.Context, tx *sql.Tx, d store.Dialect) error {
	rating := guideItemRating(d)
	// A restored dump brings either form of the guide.
	return collectCatchUpRatings(ctx, tx, "SELECT "+rating+" FROM livetv_programmes p WHERE "+rating+"<>'' UNION SELECT "+rating+" FROM livetv_airings p WHERE "+rating+"<>''")
}

// collectCatchUpRatings records the certification labels a query returns.
func collectCatchUpRatings(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	var labels []string
	for rows.Next() {
		var label string
		if err = rows.Scan(&label); err != nil {
			break
		}
		labels = append(labels, label)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	return writeCatchUpRatings(ctx, tx, labels)
}

func writeCatchUpRatings(ctx context.Context, tx *sql.Tx, labels []string) error {
	// Drive inserts in the same order for simultaneous guide imports.
	slices.Sort(labels)
	for batch := range slices.Chunk(slices.Compact(labels), 100) {
		values := make([]string, 0, len(batch))
		args := make([]any, 0, len(batch)*2)
		for _, label := range batch {
			values = append(values, "(?,?)")
			args = append(args, label, int(contentrating.EnforceLevelOf(label)))
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO livetv_catchup_ratings(label,level) VALUES "+strings.Join(values, ",")+" ON CONFLICT(label) DO NOTHING", args...); err != nil {
			return err
		}
	}
	return nil
}
