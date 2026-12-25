package livetv

import (
	"context"
	"database/sql"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const version = 39
	store.Register("livetv", version, `SELECT 1;`)
	for _, column := range []string{"search_name", "search_id", "search_names"} {
		store.RegisterLocalColumn("livetv_guide_channels", column)
	}
	ddl := postgresGuideSearchSchema()
	store.RegisterDialect("livetv", version, store.Postgres, ddl)
	store.RegisterPostgresApply("livetv", version, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
		return backfillGuideSearch(ctx, tx)
	})
	store.RegisterRestore("livetv_guide_search", func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreDialect(ctx) == store.Postgres {
			return backfillGuideSearch, nil
		}
		return nil, nil
	})
}

func postgresGuideSearchSchema() string {
	// Generate the same simple lowercase mapping strings.ToLower uses in Go.
	// The write trigger also covers imports, refreshes, and direct SQL writes.
	var from, to strings.Builder
	for _, r := range unicode.CaseRanges {
		for cp := r.Lo; cp <= r.Hi; cp++ {
			ch := rune(cp)
			if folded := unicode.ToLower(ch); folded != ch {
				from.WriteRune(ch)
				to.WriteRune(folded)
			}
		}
	}
	return `
CREATE FUNCTION livetv_guide_search_fold(value text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT CASE WHEN octet_length(value) = length(value)
  THEN translate(value, 'ABCDEFGHIJKLMNOPQRSTUVWXYZ', 'abcdefghijklmnopqrstuvwxyz')
  ELSE translate(value, '` + from.String() + `', '` + to.String() + `') END
$$;
ALTER TABLE livetv_guide_channels
 ADD COLUMN search_name text COLLATE "C",
 ADD COLUMN search_id text COLLATE "C",
 ADD COLUMN search_names text COLLATE "C";
CREATE FUNCTION livetv_guide_search_fill() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 NEW.search_name := livetv_guide_search_fold(NEW.name);
 NEW.search_id := livetv_guide_search_fold(NEW.guide_id);
 NEW.search_names := livetv_guide_search_fold(NEW.names);
 RETURN NEW;
END;
$$;
CREATE TRIGGER livetv_guide_search_fill BEFORE INSERT OR UPDATE OF name, guide_id, names ON livetv_guide_channels
 FOR EACH ROW EXECUTE FUNCTION livetv_guide_search_fill();`
}

// Walk the primary key once in bounded batches for migrations and for logical
// restores, which suspend triggers and may import rows without search keys.
// The tuple IDs let the update go straight to the selected rows in each batch.
func backfillGuideSearch(ctx context.Context, tx *sql.Tx) error {
	const batchSize = 1000
	var source, id, after string
	args := []any{batchSize}
	for {
		err := tx.QueryRowContext(ctx, `WITH batch AS (
			SELECT ctid FROM livetv_guide_channels
			WHERE search_name IS NULL`+after+` ORDER BY source_id, guide_id LIMIT ?
		), updated AS (
			UPDATE livetv_guide_channels g
			SET search_name=livetv_guide_search_fold(g.name), search_id=livetv_guide_search_fold(g.guide_id), search_names=livetv_guide_search_fold(g.names)
			WHERE g.ctid = ANY (ARRAY(SELECT ctid FROM batch))
			RETURNING g.source_id, g.guide_id
		)
		SELECT source_id, guide_id FROM updated ORDER BY source_id DESC, guide_id DESC LIMIT 1`, args...).Scan(&source, &id)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		after = ` AND (source_id, guide_id) > (?, ?)`
		args = []any{source, id, batchSize}
	}
}

func postgresGuideSearchCTE(form guideForm) string {
	return `WITH gc(source_id, guide_id, name, logo, search_name, search_id, search_names) AS (
	SELECT source_id, guide_id, name, logo, search_name, search_id, search_names FROM livetv_active_guide_channels
	UNION ALL
	SELECT source_id, channel_id, channel_id, '',
		livetv_guide_search_fold(channel_id), livetv_guide_search_fold(channel_id), '[]'
	FROM (SELECT DISTINCT p.source_id, p.channel_id` + guideProgrammeChannels(form) + `) legacy
)`
}
