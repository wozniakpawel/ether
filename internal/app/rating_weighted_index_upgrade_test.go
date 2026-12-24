package app

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// The weighted-rating indexes are a migration of their own
// (catalog_rating_weighted/1). A database from before it opens as a server
// opens it without them, gets them from the online upgrade (SQLite) or the
// deferred concurrent builds (PostgreSQL), and keeps the plain rating
// index exactly as it was. A new database has them on creation.
func TestWeightedRatingIndexUpgrade(t *testing.T) {
	const component = "catalog_rating_weighted"
	weighted := []string{"catalog_titles_rating_weighted_asc", "catalog_titles_rating_weighted_desc"}
	const plain = "catalog_plex_cover_rating_asc"

	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		t.Run(string(dialect), func(t *testing.T) {
			dsn := os.Getenv(store.TestPostgresEnv)
			if dialect == store.Postgres && dsn == "" {
				t.Skip("ETHER_TEST_POSTGRES is not set")
			}
			options := func() store.Options {
				o := store.Options{DataDir: t.TempDir(), Logger: quietLog(), DeferPlannerStats: true}
				if dialect == store.Postgres {
					o.URL = postgresSchemaURL(t, dsn)
				}
				return o
			}
			open := func(ctx context.Context, opts store.Options, online bool) *sql.DB {
				t.Helper()
				opts.OnlineUpgrade, opts.DeferPostgresIndexes = online, online
				db, _, err := store.OpenWith(ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
				return db
			}
			indexExists := func(db *sql.DB, name string) bool {
				t.Helper()
				if dialect == store.SQLite {
					return sqliteIndexExists(t, db, name)
				}
				ok, err := store.PostgresIndexValid(t.Context(), db, name)
				if err != nil {
					t.Fatal(err)
				}
				return ok
			}
			assertIndexes := func(db *sql.DB, want bool) {
				t.Helper()
				for _, name := range weighted {
					if got := indexExists(db, name); got != want {
						t.Fatalf("index %s exists = %t, want %t", name, got, want)
					}
				}
			}
			assertReceipt := func(db *sql.DB, want bool) {
				t.Helper()
				if got, err := store.Applied(t.Context(), db, component, 1); err != nil || got != want {
					t.Fatalf("receipt %s/1 present = %t, want %t: %v", component, got, want, err)
				}
			}
			plainDefinitions := func(db *sql.DB) string {
				t.Helper()
				q := `SELECT name,sql FROM sqlite_master WHERE type='index' AND name='` + plain + `'`
				if dialect == store.Postgres {
					q = `SELECT indexname,indexdef FROM pg_indexes WHERE schemaname=current_schema() AND indexname='` + plain + `'`
				}
				return queryLines(t, db, q)
			}

			t.Run("new database", func(t *testing.T) {
				db := open(t.Context(), options(), true)
				assertReceipt(db, true)
				assertIndexes(db, true)
			})

			for _, mode := range []string{"finish online", "finish offline after online open"} {
				t.Run(mode, func(t *testing.T) {
					ctx := t.Context()
					opts := options()
					old := open(store.WithMigrationCeiling(ctx, map[string]int{component: 0}), opts, false)
					if _, err := old.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,adult,detail,popularity,rating,vote_count,fetched_at)
						VALUES (1,'movie','Popular','popular',946684800,1,0,1,1,8.2,19000,1),
						       (2,'movie','Thin','thin',946684800,1,0,1,1,8.4,250,1)`); err != nil {
						t.Fatal(err)
					}
					assertReceipt(old, false)
					assertIndexes(old, false)
					before := plainDefinitions(old)
					if before == "" {
						t.Fatal("the database from before has no plain rating index")
					}
					if err := old.Close(); err != nil {
						t.Fatal(err)
					}

					// Opening as a server leaves the build to online work.
					db := open(ctx, opts, true)
					assertReceipt(db, false)
					assertIndexes(db, false)
					switch {
					case mode == "finish offline after online open":
						if err := db.Close(); err != nil {
							t.Fatal(err)
						}
						db = open(ctx, opts, false)
					case dialect == store.Postgres:
						runDeferredPostgres(t, db)
					default:
						if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
							t.Fatal(err)
						}
					}
					assertReceipt(db, true)
					assertIndexes(db, true)
					if after := plainDefinitions(db); after != before {
						t.Fatalf("plain rating index changed:\nbefore %q\nafter  %q", before, after)
					}
					if got := queryLines(t, db, `SELECT COUNT(*) FROM catalog_titles`); got != "2|\n" {
						t.Fatalf("catalogue rows = %q", got)
					}
				})
			}
		})
	}
}
