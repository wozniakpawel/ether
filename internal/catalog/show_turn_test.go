package catalog

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func showTurnCatalog(t *testing.T) *Catalog {
	t.Helper()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("only PostgreSQL runs several writers")
	}
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	if err := c.UpsertDetailedTitle(t.Context(), core.Title{Key: core.ShowKey(95), Type: core.TypeShow, IDs: core.IDs{TMDB: 95}, Title: "Series", Released: metadataDate("2021-10-29")}); err != nil {
		t.Fatal(err)
	}
	return c
}

func showTurnSeason(n int) core.Title {
	return core.Title{Key: core.SeasonKey(95, n), Type: core.TypeSeason, ShowKey: core.ShowKey(95), Season: n, Title: fmt.Sprint("Season ", n), Released: metadataDate("2021-10-29")}
}

// Seasons of one series are written one after another. Those that wait hold no
// connection, or two opened series would take every one the pool has.
func TestWaitingSeasonWritesHoldNoConnection(t *testing.T) {
	c := showTurnCatalog(t)
	holder, err := c.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err := store.LockCatalogueTitles(t.Context(), holder, []int64{int64(core.ShowKey(95))}, nil, nil); err != nil {
		t.Fatal(err)
	}
	const seasons = 6
	before := c.db.Stats().InUse
	errs := make(chan error, seasons)
	for n := 1; n <= seasons; n++ {
		go func() { errs <- c.UpsertDetailedTitle(t.Context(), showTurnSeason(n)) }()
	}
	key := showTurnKey{show: core.ShowKey(95)}
	for arrived := 0; arrived < seasons; runtime.Gosched() {
		if in := c.db.Stats().InUse - before; in > 1 {
			t.Fatalf("%d connections wait for one series", in)
		}
		c.showTurns.mu.Lock()
		if turn := c.showTurns.live[key]; turn != nil {
			arrived = turn.users
		}
		c.showTurns.mu.Unlock()
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	for range seasons {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if n := len(c.showTurns.live); n != 0 {
		t.Errorf("%d turns left over", n)
	}
}

// A background write of a series can wait long for a background connection.
// Nobody a person waits for stands behind it.
func TestSeasonWritePassesABackgroundOneOfTheSameSeries(t *testing.T) {
	c := showTurnCatalog(t)
	leave, err := c.enterShowTurn(store.WithBackgroundDB(t.Context()), []upsertItem{{t: showTurnSeason(1)}})
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	if err := c.UpsertDetailedTitle(t.Context(), showTurnSeason(1)); err != nil {
		t.Fatal(err)
	}
}
