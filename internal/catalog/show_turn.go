package catalog

import (
	"context"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// showTurns lets PostgreSQL writes of one series start one after another.
// They all lock the series (lockUpsertShows), so the database runs them one at
// a time anyway, but there each waiting transaction holds a connection. Two
// series loading six seasons each held the whole pool that way.
type showTurns struct {
	mu   sync.Mutex
	live map[showTurnKey]*showTurn
}

// showTurnKey keeps background writes in a line of their own: their holder can
// wait for one of the few background connections, and nobody a person waits
// for may stand behind it.
type showTurnKey struct {
	show       core.RatingKey
	background bool
}

type showTurn struct {
	taken chan struct{}
	users int
}

// enterShowTurn waits for the turn of the one series items belong to, holding
// no connection. A batch of several series, or a write inside another catalogue
// write, takes no turn: it could wait for one whose holder waits for it. leave
// may be called twice.
func (c *Catalog) enterShowTurn(ctx context.Context, items []upsertItem) (leave func(), err error) {
	show := onlySeries(items)
	if show == 0 || store.DialectOf(c.db) != store.Postgres || ctx.Value(catalogWriteRunKey{}) != nil {
		return func() {}, nil
	}
	key := showTurnKey{show: show, background: store.SQLiteBackgroundWriter(ctx)}
	t := &c.showTurns
	t.mu.Lock()
	turn := t.live[key]
	if turn == nil {
		if t.live == nil {
			t.live = make(map[showTurnKey]*showTurn)
		}
		turn = &showTurn{taken: make(chan struct{}, 1)}
		t.live[key] = turn
	}
	turn.users++
	t.mu.Unlock()
	done := func() {
		t.mu.Lock()
		if turn.users--; turn.users == 0 {
			delete(t.live, key)
		}
		t.mu.Unlock()
	}
	select {
	case turn.taken <- struct{}{}:
		return sync.OnceFunc(func() { <-turn.taken; done() }), nil
	case <-ctx.Done():
		done()
		return nil, ctx.Err()
	}
}

// onlySeries is the series every item belongs to, or 0.
func onlySeries(items []upsertItem) core.RatingKey {
	var show core.RatingKey
	for i := range items {
		var of core.RatingKey
		switch t := &items[i].t; t.Type {
		case core.TypeShow:
			of = t.Key
		case core.TypeSeason, core.TypeEpisode:
			of = t.ShowKey
		}
		if of == 0 || show != 0 && of != show {
			return 0
		}
		show = of
	}
	return show
}
