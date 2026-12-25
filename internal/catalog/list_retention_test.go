package catalog

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type gatedListTMDB struct {
	TMDB
	mu      sync.Mutex
	shows   []tmdb.TVShow
	err     error
	gate    chan struct{}
	entered chan struct{}
}

func (g *gatedListTMDB) TVList(ctx context.Context, _ string, _ int) (*tmdb.Paged[tmdb.TVShow], error) {
	g.mu.Lock()
	gate := g.gate
	entered := g.entered
	g.entered = nil
	g.mu.Unlock()
	if entered != nil {
		close(entered)
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return nil, g.err
	}
	return &tmdb.Paged[tmdb.TVShow]{Results: slices.Clone(g.shows), TotalPages: 1}, nil
}

func (g *gatedListTMDB) TVDetails(_ context.Context, id int64) (*tmdb.TVDetails, error) {
	return &tmdb.TVDetails{
		TVShow: tmdb.TVShow{
			ID:           id,
			Name:         "Show",
			FirstAirDate: "2026-01-10",
			VoteAverage:  8.1,
			VoteCount:    1200,
			Popularity:   90,
		},
	}, nil
}

func (g *gatedListTMDB) TVDetailsFresh(ctx context.Context, id int64) (*tmdb.TVDetails, error) {
	return g.TVDetails(ctx, id)
}

// Issue #1304: Catalog.List must never block zero-wait client paths on cold or
// expired TMDB list reads, must serve last-good titles stale-while-revalidate
// when listTTL expires or TMDB fails/returns empty, and must not wipe listCache
// when UpdateConfig receives an unchanged config.
func TestCatalogListKeepsLastGoodTitlesAndNeverBlocksClientReads(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	showA := tmdb.TVShow{ID: 701, Name: "Airing A", FirstAirDate: "2026-01-10", VoteAverage: 8.1, VoteCount: 1200, Popularity: 90}
	showB := tmdb.TVShow{ID: 702, Name: "Airing B", FirstAirDate: "2026-02-10", VoteAverage: 8.3, VoteCount: 1400, Popularity: 95}

	coldGate := make(chan struct{})
	coldEntered := make(chan struct{})
	client := &gatedListTMDB{
		shows:   []tmdb.TVShow{showA},
		gate:    coldGate,
		entered: coldEntered,
	}

	cfg := config.Catalog{Language: "en-US", Region: "US"}
	c, err := New(db, client, cfg, nil, WithNow(nowFn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)

	// 1. Cold client read with WithReadWaitBudget(..., 0) returns immediately
	// without waiting on coldGate, while starting background hydration.
	clientCtx := WithReadWaitBudget(core.WithLocalResponse(ctx), 0)
	coldItems, err := c.List(clientCtx, "airing_today", core.TypeShow, 20)
	if err != nil || len(coldItems) != 0 {
		t.Fatalf("cold zero-budget client read = (%v, %v), want empty non-blocking", coldItems, err)
	}
	<-coldEntered
	client.mu.Lock()
	client.gate = nil
	client.mu.Unlock()
	close(coldGate)

	// Wait for background hydration to populate listCache.
	var warm []core.Title
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		c.listMu.Lock()
		populated := len(c.listCache) > 0
		c.listMu.Unlock()
		if populated {
			warm, err = c.List(clientCtx, "airing_today", core.TypeShow, 20)
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if len(warm) != 1 || warm[0].Key != core.ShowKey(701) {
		t.Fatalf("warm list after background hydration = %+v, want ShowKey(701)", warm)
	}

	// 2. Idempotent UpdateConfig with unchanged config keeps listCache intact.
	c.UpdateConfig(cfg)
	c.listMu.Lock()
	cachedCount := len(c.listCache)
	c.listMu.Unlock()
	if cachedCount == 0 {
		t.Fatal("unchanged UpdateConfig wiped listCache")
	}

	// 3. Advance past listTTL: LocalResponse read serves stale ShowKey(701)
	// immediately even while TMDB is blocked, and if TMDB fails, synchronous
	// reads also retain ShowKey(701).
	advance(c.listTTL + time.Minute)
	refreshGate := make(chan struct{})
	refreshEntered := make(chan struct{})
	client.mu.Lock()
	client.gate = refreshGate
	client.entered = refreshEntered
	client.err = errors.New("tmdb 502")
	client.mu.Unlock()

	staleServed, err := c.List(core.WithLocalResponse(ctx), "airing_today", core.TypeShow, 20)
	if err != nil || len(staleServed) != 1 || staleServed[0].Key != core.ShowKey(701) {
		t.Fatalf("expired LocalResponse read = (%+v, %v), want preserved ShowKey(701)", staleServed, err)
	}
	<-refreshEntered
	client.mu.Lock()
	client.gate = nil
	client.mu.Unlock()
	close(refreshGate)

	// Wait for the failed background hydration slot to finish, then advance past
	// retryTTL and verify synchronous List still keeps ShowKey(701) on error
	// and on empty upstream response.
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		c.hydrateMu.Lock()
		busy := len(c.hydrating) > 0
		c.hydrateMu.Unlock()
		if !busy {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	advance(c.listTTL + time.Minute)
	afterErr, err := c.List(ctx, "airing_today", core.TypeShow, 20)
	if err != nil || len(afterErr) != 1 || afterErr[0].Key != core.ShowKey(701) {
		t.Fatalf("synchronous read on TMDB error = (%+v, %v), want preserved ShowKey(701)", afterErr, err)
	}

	advance(c.listTTL + time.Minute)
	client.mu.Lock()
	client.err = nil
	client.shows = nil
	client.mu.Unlock()
	afterEmpty, err := c.List(ctx, "airing_today", core.TypeShow, 20)
	if err != nil || len(afterEmpty) != 1 || afterEmpty[0].Key != core.ShowKey(701) {
		t.Fatalf("synchronous read on empty TMDB feed = (%+v, %v), want preserved ShowKey(701)", afterEmpty, err)
	}

	// 4. Fresh non-empty TMDB response replaces the preserved titles.
	advance(c.listTTL + time.Minute)
	client.mu.Lock()
	client.shows = []tmdb.TVShow{showB}
	client.mu.Unlock()
	replaced, err := c.List(ctx, "airing_today", core.TypeShow, 20)
	if err != nil || len(replaced) != 1 || replaced[0].Key != core.ShowKey(702) {
		t.Fatalf("recovered list = (%+v, %v), want ShowKey(702)", replaced, err)
	}
}
