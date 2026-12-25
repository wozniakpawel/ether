package viewerpolicy

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// A refresh of a TV guide writes its rows in many short transactions. With a
// trigger on them each one advanced the epoch, and for as long as it ran every
// page built for a viewer counted as old at once. The import advances the epoch
// itself, once, after the last of them (Advance).
func init() {
	drop := func(d store.Dialect) string {
		var ddl string
		for _, table := range []string{"livetv_programmes", "livetv_guide_channels"} {
			for _, event := range []string{"insert", "update", "delete"} {
				trigger := "DROP TRIGGER IF EXISTS viewer_policy_" + table + "_" + event
				if d == store.Postgres {
					ddl += pgGuard(table, trigger+" ON "+table)
				} else {
					ddl += trigger + ";"
				}
			}
		}
		return ddl
	}
	store.Register("viewer_policy", 16, "SELECT 1;")
	store.RegisterSQLiteApply("viewer_policy", 16, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, drop(store.SQLite))
		return err
	})
	store.RegisterDialect("viewer_policy", 16, store.Postgres, drop(store.Postgres))
}
