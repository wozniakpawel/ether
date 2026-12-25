// Package viewerpolicy fences authorization snapshots against durable policy writes.
package viewerpolicy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

var ErrChanged = errors.New("viewer policy changed")

// Tables includes every durable input to row visibility and membership. A global
// epoch deliberately invalidates other viewers too; issuance retries once.
var tables = []string{
	"auth_users", "auth_membership_epoch", "identity_links", "clusterconfig_shared",
	"personalize_home_layout", "personalize_overrides", "personalize_discovery_hidden",
	"favorites_items", "favorites_mirror", "notinterested_titles", "notinterested_revisions",
	"collections_specs", "collections_members", "collections_names", "collections_external",
	"state_playlists", "state_playlist_items", "state_playlist_markers",
	"catalog_titles", "catalog_genres", "catalog_studios", "catalog_countries", "catalog_keywords", "catalog_credits", "catalog_collections", "catalog_home_release", "catalog_home_release_dates",
	"livetv_policies", "livetv_channels", "livetv_sources", "livetv_programmes", "livetv_guide_channels", "safety_policies", "episodeorder_preferences", "episodeorder_groups",
}

const authPolicyColumns = "active, owner_enabled, plex_shared, is_owner, origin, plex_id, restricted, plex_sections, allowed_libraries, max_content_rating"

const schema = `CREATE TABLE viewer_policy_epoch (id INTEGER PRIMARY KEY CHECK(id=1), generation BIGINT NOT NULL CHECK(generation>=0)); INSERT INTO viewer_policy_epoch(id,generation) VALUES(1,1);`

func init() {
	store.RegisterAfter("viewer_policy", "auth", "identity_links", "clusterconfig", "personalize", "personalize_discovery", "favorites", "notinterested", "collections", "state", "catalog", "livetv", "safety", "episodeorder")
	store.Register("viewer_policy", 1, schema)
	store.RegisterSQLiteApply("viewer_policy", 1, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, schema); err != nil {
			return err
		}
		for _, table := range tables {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				continue
			} // Partial binaries have only their registered components.
			for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
				operation := event
				if event == "UPDATE" && table == "auth_users" {
					operation = "UPDATE OF " + authPolicyColumns
				}
				if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER viewer_policy_%s_%s AFTER %s ON %s BEGIN UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1; END;`, table, strings.ToLower(event), operation, table)); err != nil {
					return err
				}
			}
		}
		return nil
	})
	pg := schema + ` CREATE FUNCTION viewer_policy_bump() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1; RETURN NULL; END $$;`
	for _, table := range tables {
		operation := "INSERT OR UPDATE OR DELETE"
		if table == "auth_users" {
			operation = "INSERT OR UPDATE OF " + authPolicyColumns + " OR DELETE"
		}
		pg += fmt.Sprintf(` DO $$ BEGIN IF to_regclass('%s') IS NOT NULL THEN EXECUTE 'CREATE TRIGGER viewer_policy_%s AFTER %s ON %s FOR EACH STATEMENT EXECUTE FUNCTION viewer_policy_bump()'; END IF; END $$;`, table, table, operation, table)
	}
	store.RegisterDialect("viewer_policy", 1, store.Postgres, pg)
	store.RegisterRestore("viewer_policy", restoreEpoch, "viewer_policy_epoch", "viewer_policy_pending")
}

// restoreEpoch advances the epoch once past both the restored value and the
// target's own, which a logical restore replaces. PostgreSQL restores with
// policy triggers suspended, so this is the restore's single policy write.
func restoreEpoch(ctx context.Context, tx *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
	var before int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(generation),0) FROM viewer_policy_generation`).Scan(&before); err != nil {
		return nil, err
	}
	return func(ctx context.Context, tx *sql.Tx) error {
		if store.RestoreDialect(ctx) == store.Postgres {
			if _, err := tx.ExecContext(ctx, `DELETE FROM viewer_policy_pending`); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO viewer_policy_epoch(id,generation) VALUES(1,?)
			ON CONFLICT(id) DO UPDATE SET generation=CASE WHEN viewer_policy_epoch.generation>=excluded.generation THEN viewer_policy_epoch.generation+1 ELSE excluded.generation END`, before+1)
		return err
	}, nil
}

func Read(ctx context.Context, db *sql.DB) (int64, error) {
	var generation int64
	err := db.QueryRowContext(ctx, `SELECT generation FROM viewer_policy_generation WHERE id=1`).Scan(&generation)
	return generation, err
}

// CheckReadSnapshot validates an already-built read response at the statement
// snapshot. A concurrent uncommitted write stays outside that snapshot. Shared
// config and the epoch must be checked by the same statement.
func CheckReadSnapshot(ctx context.Context, db *sql.DB, epoch, version int64, clustered bool) error {
	if !clustered {
		generation, err := Read(ctx, db)
		if err != nil {
			return err
		}
		if generation != epoch {
			return ErrChanged
		}
		return nil
	}
	var generation, currentVersion int64
	err := db.QueryRowContext(ctx, `SELECT generation,
		COALESCE((SELECT version FROM clusterconfig_shared WHERE id=1),0)
		FROM viewer_policy_generation WHERE id=1`).Scan(&generation, &currentVersion)
	if err != nil {
		return err
	}
	if generation != epoch || currentVersion != version {
		return ErrChanged
	}
	return nil
}

// Fence holds policy publication until the authority transaction commits.
// PostgreSQL callers use READ COMMITTED so the query after locking sees any
// writer that committed while the lock was being acquired.
func Fence(ctx context.Context, db *sql.DB, tx *sql.Tx, expected int64) error {
	query := `SELECT generation FROM viewer_policy_epoch WHERE id=1`
	if store.DialectOf(db) == store.Postgres {
		if _, err := tx.ExecContext(ctx, `LOCK TABLE viewer_policy_epoch IN SHARE MODE`); err != nil {
			return err
		}
		// A transaction that changed policy cannot certify an earlier epoch.
		// Its own pending marker is included in the generation it reads.
		query = `SELECT generation FROM viewer_policy_generation WHERE id=1`
	} else {
		res, err := tx.ExecContext(ctx, `UPDATE viewer_policy_epoch SET generation=generation WHERE id=1`)
		if err != nil {
			return err
		}
		count, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return ErrChanged
		}
	}
	var generation int64
	if err := tx.QueryRowContext(ctx, query).Scan(&generation); err != nil {
		return err
	}
	if generation != expected {
		return ErrChanged
	}
	return nil
}

// Bump publishes a configuration policy transition before releasing its lease barrier.
func Bump(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`)
	return err
}

// Advance publishes a change of policy inputs that no trigger watches, with
// the transaction that makes it.
func Advance(ctx context.Context, tx *sql.Tx, d store.Dialect) error {
	advance := `UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`
	if d == store.Postgres {
		advance = `SELECT viewer_policy_advance()`
	}
	_, err := tx.ExecContext(ctx, advance)
	return err
}
