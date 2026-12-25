package catalog

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Correcting old sort titles waits while the write-ahead log is over its budget, as
// every long run of writes does, and goes on once the log has been cut.
func TestSortTitlesWaitForTheLog(t *testing.T) {
	ctx := store.WithSQLiteBackgroundWriter(t.Context())
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for i := range int64(300) {
		exec(`INSERT INTO catalog_titles(key,type,title,sort_title) VALUES(?,'movie','#Alive','#alive')`, int64(core.MovieKey(i+1)))
	}
	exec(`DELETE FROM catalog_meta WHERE k=?`, sortTitleFoldedKey)
	old := func() (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles WHERE sort_title='#alive'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	reader, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var n int
	if _, err := reader.ExecContext(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if err := reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	exec(`CREATE TABLE test_log AS SELECT zeroblob(80*1024*1024) AS filler`)
	for _, step := range []func(context.Context){
		func(ctx context.Context) { _ = store.WaitWALBudget(ctx, db) }, // the log is held from here on
		c.ensureSortTitlesFolded,
	} {
		short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		step(short)
		cancel()
	}
	if n := old(); n != 300 {
		t.Fatalf("%d of 300 sort titles were written behind a log that has to be cut", 300-n)
	}
	if _, err := reader.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil { // its return to the pool lets the log be cut
		t.Fatal(err)
	}
	c.ensureSortTitlesFolded(ctx)
	if n := old(); n != 0 || c.getMeta(ctx, sortTitleFoldedKey) != sortTitleFoldedVersion {
		t.Fatalf("%d of 300 are still old", n)
	}
}
