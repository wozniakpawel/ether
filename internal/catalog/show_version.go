package catalog

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// catalog_show_version has one row for each series whose episodes changed: a
// random number, new with every write that changes one of them. What was worked
// out from the episodes of a series holds as long as its number stays, on every
// node (show_episodes.go). A series without a row has not changed since the table
// was made. Row 0 stands for the table: it changes when a restore replaced all.
//
// The writes that count are those of the aired queue (show_aired.go), and those
// of a season's own count of episodes. On SQLite the number is drawn when the
// queue is emptied, so a title write has no more to compile than before. On
// PostgreSQL the refresh draws it, once it holds the lock of the series.
const (
	showVersionComponent = "catalog_show_version"
	showVersionTable     = "catalog_show_version"
)

const showVersionTableSQL = `CREATE TABLE ` + showVersionTable + `(key BIGINT PRIMARY KEY, version BIGINT NOT NULL);
`

const showVersionSeasonColumns = "child_count,detail"

func showVersionSeasonChanged(distinct string) string {
	return "NEW.type='season' AND (OLD.child_count " + distinct + " NEW.child_count OR OLD.detail " + distinct + " NEW.detail)"
}

var sqliteShowVersionSchema = showVersionTableSQL + `INSERT INTO ` + showVersionTable + `(key,version) VALUES(0,random());
CREATE TRIGGER catalog_show_version_draw AFTER DELETE ON catalog_show_aired_pending BEGIN
 INSERT INTO ` + showVersionTable + `(key,version) VALUES(OLD.key,random()) ON CONFLICT(key) DO UPDATE SET version=excluded.version;
END;
CREATE TRIGGER catalog_show_version_season AFTER UPDATE OF ` + showVersionSeasonColumns + ` ON catalog_titles WHEN ` + showVersionSeasonChanged("IS NOT") + `
 BEGIN ` + sqliteShowAiredQueue("new") + ` END;
`

const pgShowVersionDraw = "CAST(random()*9e18 AS BIGINT)"

// The refresh of show_aired.go, and at its end the new numbers.
var postgresShowVersionSchema = showVersionTableSQL + `INSERT INTO ` + showVersionTable + `(key,version) VALUES(0,` + pgShowVersionDraw + `);
` + strings.Replace(strings.Replace(postgresShowAiredRefresh, "CREATE FUNCTION", "CREATE OR REPLACE FUNCTION", 1), "\nEND $$;", `
 EXECUTE $q$INSERT INTO `+showVersionTable+`(key,version) SELECT k,`+pgShowVersionDraw+` FROM unnest($1) k WHERE k IS NOT NULL ORDER BY k
  ON CONFLICT(key) DO UPDATE SET version=excluded.version$q$ USING shows;
END $$;`, 1) + `
CREATE TRIGGER catalog_show_version_season AFTER UPDATE OF ` + showVersionSeasonColumns + ` ON catalog_titles
 FOR EACH ROW WHEN (` + showVersionSeasonChanged("IS DISTINCT FROM") + `) EXECUTE FUNCTION catalog_show_aired_change();
`

func init() {
	store.RegisterAfter(showVersionComponent, "catalog", showAiredComponent)
	store.Register(showVersionComponent, 1, "")
	create := func(schema string) func(context.Context, *sql.Tx, string) (string, bool, error) {
		return func(ctx context.Context, tx *sql.Tx, _ string) (string, bool, error) {
			_, err := tx.ExecContext(ctx, schema)
			return "", err == nil, err
		}
	}
	store.RegisterSQLiteChunks(showVersionComponent, 1, create(sqliteShowVersionSchema))
	store.RegisterPostgresChunks(showVersionComponent, 1, create(postgresShowVersionSchema))
	store.RegisterLocalTable(showVersionTable)
	store.RegisterRestore(showVersionComponent, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			draw := "random()"
			if store.RestoreDialect(ctx) == store.Postgres {
				draw = pgShowVersionDraw
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+showVersionTable); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO `+showVersionTable+`(key,version) VALUES(0,`+draw+`)`)
			return err
		}, nil
	}, showVersionTable)
}

// showVersions reads the numbers of keys, and that of the table as key 0. A
// database whose update has not come this far has none: ok is false.
func showVersions(ctx context.Context, db *sql.DB, keys []core.RatingKey) (versions map[core.RatingKey]int64, ok bool, err error) {
	keys = append([]core.RatingKey{0}, keys...)
	rows, err := store.QueryRead(ctx, db, `SELECT key,version FROM `+showVersionTable+` WHERE key IN (`+jsonIntegerRows(db)+`)`, ratingKeyJSON(keys))
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	versions = make(map[core.RatingKey]int64, len(keys))
	for rows.Next() {
		var key, version int64
		if err := rows.Scan(&key, &version); err != nil {
			return nil, false, err
		}
		versions[core.RatingKey(key)] = version
	}
	_, ok = versions[0]
	return versions, ok, rows.Err()
}
