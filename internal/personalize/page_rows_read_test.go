package personalize

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

func TestPageRowsAreReadTogetherWithinOneLimit(t *testing.T) {
	ids := make([]string, 30)
	for i := range ids {
		ids[i] = fmt.Sprint(i)
	}
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		reading, most := 0, 0
		load := func(ctx context.Context, id string) (*core.CollectionRow, error) {
			mu.Lock()
			reading++
			most = max(most, reading)
			mu.Unlock()
			defer func() { mu.Lock(); reading--; mu.Unlock() }()
			select {
			case <-time.After(time.Second):
				return &core.CollectionRow{CollectionID: id}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		ctx, start := reqmemo.With(t.Context()), time.Now()
		read, unread := readPageRows(ctx, true, ids, load)
		if took := time.Since(start); took != pageRowsWait || !unread || most != pageRowReaders {
			t.Errorf("%d rows after %s, unread %t, %d at once", len(read), took, unread, most)
		}
		for _, id := range ids[:6] {
			if read[id] == nil {
				t.Errorf("row %s is missing, but not all after it", id)
			}
		}
		// The limit is one for the page, whoever asks next.
		if more, unread := readPageRows(ctx, true, ids, load); len(more) != 0 || !unread || time.Since(start) != pageRowsWait {
			t.Errorf("%d more rows after %s", len(more), time.Since(start))
		}
		// The owner's preview gets all of them.
		if all, unread := readPageRows(ctx, false, ids, load); len(all) != len(ids) || unread {
			t.Errorf("preview: %d rows, unread %t", len(all), unread)
		}
	})
	gone := func(context.Context, string) (*core.CollectionRow, error) { return nil, core.ErrNotFound }
	if read, unread := readPageRows(t.Context(), true, ids, gone); len(read) != 0 || unread {
		t.Errorf("deleted rows: %d read, unread %t", len(read), unread)
	}
}

// publishedCollections has rows that a page can read for itself. The reads of
// the build behind the page never end.
type publishedCollections struct {
	gatedCollections
	reads  []string
	broken string
}

func (c *publishedCollections) LayoutPublishedRow(_ context.Context, _ *core.User, _ core.HubContext, id string) (*core.CollectionRow, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads = append(c.reads, id)
	if id == c.broken {
		return nil, errors.New("disk busy")
	}
	i := slices.IndexFunc(c.rows, func(row core.CollectionRow) bool { return row.CollectionID == id })
	row := c.rows[i]
	return &row, nil
}

// The libraries of one Home show parts of the same collections. They are read
// once, and one that fails costs only itself and leaves the page unfinished.
func TestLibrariesOfOneHomeReadItsCollectionsOnce(t *testing.T) {
	cols := &publishedCollections{broken: "5"}
	cols.gate = make(chan struct{})
	h := newHarness(t, func(o *Options) {
		cat := o.Catalog.(*fakeCatalog)
		for id := range 6 {
			cols.rows = append(cols.rows, core.CollectionRow{CollectionID: fmt.Sprint(id + 1), Hub: core.Hub{
				ID: fmt.Sprintf("collection.%d", id+1), Title: fmt.Sprint("Row ", id+1), Type: core.TypeMovie,
				Items: []core.Title{cat.titles[movieKey(8, id)], cat.titles[movieKey(9, id)]}}})
		}
		o.Collections = cols
	})
	t.Cleanup(func() { close(cols.gate) })
	var page []core.Row
	for id := range 6 {
		page = append(page, prow(fmt.Sprint(KindCollectionPrefix, id+1), core.PlacementPinned, id+1))
	}
	mustSavePage(t, h.e, rpage(core.PageHome, page...))
	pending := false
	ctx := reqmemo.With(core.WithPublishedCollectionReads(core.WithHomeWorkPending(t.Context(), func() { pending = true })))
	u := &core.User{ID: 7}
	for _, library := range []int{1, 2, 3, 4} {
		pending = false
		hc := hubContext(testNow, core.DeviceTV)
		hc.SectionID, hc.HomeScoped = library, true
		scoped := core.WithLibraryVisibilityScope(ctx, core.Filter{Type: core.TypeMovie})
		rows, _ := h.e.ownerRows(scoped, u, hc, core.TypeMovie, h.e.planFor(scoped, u.ID, surfHome), false, nil)
		var got []string
		for _, row := range rows {
			got = append(got, row.id)
		}
		if want := []string{"collection.1", "collection.2", "collection.3", "collection.4", "collection.6"}; !slices.Equal(got, want) || !pending {
			t.Errorf("library %d: %q, pending %t", library, got, pending)
		}
	}
	slices.Sort(cols.reads)
	if !slices.Equal(cols.reads, []string{"1", "2", "3", "4", "5", "6"}) {
		t.Errorf("reads %q", cols.reads)
	}
}
