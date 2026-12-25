package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// A step takes the titles first only after it was blocked, and never without a limit on
// its statements.
func TestOnlineStepTakesTheTitlesOnlyWhenBlocked(t *testing.T) {
	lock, slow := &pgconn.PgError{Code: "55P03"}, &pgconn.PgError{Code: "57014"}
	step := migration{component: "catalog_franchise_known"}
	yields := func(errs ...error) (y postgresYields) {
		for _, err := range errs {
			y.note(step, err)
		}
		return y
	}
	slowOnes := []error{slow, slow, slow, slow, slow, slow, slow, slow, slow}
	for name, tc := range map[string]struct {
		m      migration
		yields postgresYields
		want   bool
		rest   time.Duration
	}{
		"at first":                      {step, yields(), false, 0},
		"blocked twice":                 {step, yields(lock, lock), false, 200 * time.Millisecond},
		"blocked three times":           {step, yields(lock, lock, lock), true, time.Second},
		"blocked for long":              {step, yields(append([]error{lock, lock, lock, lock, lock, lock}, lock)...), true, 4 * time.Second},
		"only slow":                     {step, yields(slowOnes...), false, 900 * time.Millisecond},
		"blocked, and needs no limit":   {step, yields(append(slowOnes, lock, lock, lock)...), false, time.Second},
		"a step that is not about them": {migration{component: "livetv"}, yields(lock, lock, lock, lock), false, 400 * time.Millisecond},
	} {
		if got := tc.yields.titlesFirst(tc.m); got != tc.want || tc.yields.rest(tc.m) != tc.rest {
			t.Errorf("%s: takes the titles %t, rests %v", name, got, tc.yields.rest(tc.m))
		}
	}
}

// A chunk that is too slow for the limit of its statements goes on without one. Nobody
// waits for a title meanwhile.
func TestSlowPostgresChunkLeavesTheTitlesAlone(t *testing.T) {
	raw := os.Getenv(TestPostgresEnv)
	if raw == "" {
		t.Skip("set " + TestPostgresEnv + " to run PostgreSQL tests")
	}
	ctx, cancel := context.WithCancel(withOnlineChunks(t.Context()))
	defer cancel()
	db, err := OpenTestPostgres(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS catalog_titles(key BIGINT PRIMARY KEY);
		CREATE TABLE IF NOT EXISTS schema_migration_progress(component TEXT, version INTEGER, cursor TEXT, PRIMARY KEY(component,version))`); err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tries := 0
	m := migration{component: "catalog_franchise_known", version: 9999, pgChunk: func(ctx context.Context, tx *sql.Tx, _ string) (string, bool, error) {
		tries++
		_, err := tx.ExecContext(ctx, `SELECT pg_sleep(1.5)`)
		return "", err == nil, err
	}}
	var longest atomic.Int64
	var reader sync.WaitGroup
	reader.Go(func() {
		for ctx.Err() == nil {
			began := time.Now()
			var n int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles`).Scan(&n); err != nil && !errors.Is(err, context.Canceled) && ctx.Err() == nil {
				t.Error(err)
				return
			}
			longest.Store(max(longest.Load(), int64(time.Since(began))))
			time.Sleep(5 * time.Millisecond)
		}
	})
	err = runPostgresMigrationChunks(ctx, conn, m)
	cancel()
	reader.Wait()
	if err != nil || tries != postgresChunkStatementYields+1 || time.Duration(longest.Load()) > time.Second {
		t.Fatalf("%d tries, a title was waited for %v, %v", tries, time.Duration(longest.Load()), err)
	}
}
