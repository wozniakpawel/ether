package livetv

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestLiveSearchMigratesFromBothVersion34Schemas(t *testing.T) {
	t.Parallel()
	for _, parent := range []string{"staging", "beta"} {
		t.Run(parent, func(t *testing.T) {
			t.Parallel()
			version := 34
			if parent == "beta" {
				version = 33
			}
			ctx := context.Background()
			capped := store.WithMigrationCeiling(ctx, map[string]int{"livetv": version})
			var db *sql.DB
			var err error
			predicate := sqliteArchiveChannel
			normalized := `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='livetv_search_programmes_insert' AND instr(sql,'livetv_search_fold')>0)`
			archiveIndexed := `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='livetv_archive_channels')`
			if url := os.Getenv(store.TestPostgresEnv); url != "" {
				db, err = store.OpenTestPostgres(capped, url)
				predicate = postgresArchiveChannel
				normalized = `SELECT to_regprocedure('livetv_programme_search_text(text)') IS NOT NULL`
				archiveIndexed = `SELECT to_regclass('livetv_archive_channels') IS NOT NULL`
			} else {
				db, err = store.OpenPath(capped, liveTVMigrationFixture(t))
			}
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			if parent == "beta" {
				if _, err := db.Exec(`CREATE INDEX livetv_archive_channels ON livetv_channels(id) WHERE ` + predicate); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`INSERT INTO schema_migrations(component, version) VALUES ('livetv', 34)`); err != nil {
					t.Fatal(err)
				}
			}

			check := func(query string, want bool) {
				t.Helper()
				var got bool
				if err := db.QueryRow(query).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Fatalf("%s = %t, want %t", query, got, want)
				}
			}
			check(normalized, parent == "staging")
			check(archiveIndexed, parent == "beta")
			if _, err := db.Exec(`INSERT INTO livetv_guide_channels(source_id,guide_id,name,names)
				VALUES ('src', 'ÉTÉ', 'ÉTÉ TV', '["НОВОСТИ"]')`); err != nil {
				t.Fatal(err)
			}
			// The guide's next form drops the triggers this looks at.
			if err := store.Migrate(store.WithMigrationCeiling(ctx, map[string]int{programmesRetired: 0}), db); err != nil {
				t.Fatal(err)
			}
			check(normalized, true)
			check(archiveIndexed, true)
			s := testService(t, Options{DB: db})
			got, err := s.GuideChannels(ctx, "été новости", "src", 10)
			if err != nil || len(got) != 1 || got[0].GuideID != "ÉTÉ" {
				t.Fatalf("GuideChannels after migration = %+v, %v, want ÉTÉ", got, err)
			}
		})
	}
}
