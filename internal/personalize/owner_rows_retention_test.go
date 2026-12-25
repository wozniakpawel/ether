package personalize

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type scriptedCollections struct {
	mu   sync.Mutex
	rows map[string]core.CollectionRow
	errs map[string]error
	nils map[string]bool
	gate chan struct{}
}

func (s *scriptedCollections) LayoutRow(_ context.Context, _ *core.User, _ core.HubContext, id string) (*core.CollectionRow, error) {
	s.mu.Lock()
	gate := s.gate
	s.mu.Unlock()
	if gate != nil {
		<-gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err, ok := s.errs[id]; ok && err != nil {
		return nil, err
	}
	if s.nils[id] {
		return nil, nil
	}
	row, ok := s.rows[id]
	if !ok {
		return nil, core.ErrNotFound
	}
	cp := row
	return &cp, nil
}

// Issue #1304: configured collection and plugin rows must keep their last good
// titles in both PreviewPage ("No titles right now") and SectionHubsFor across
// InvalidateOwnerRows() while a slow rebuild is in flight, across partial
// LayoutRow timeouts/errors after ownerRowsTTL, and across cold/empty plugin
// list reads, while core.ErrNotFound still removes deleted rows immediately.
func TestOwnerRowsKeepLastGoodAcrossInvalidationAndPartialFailure(t *testing.T) {
	cols := &scriptedCollections{
		rows: map[string]core.CollectionRow{},
		errs: map[string]error{},
		nils: map[string]bool{},
	}
	var initialNew, updatedNew, initialNetflix []core.Title
	h := newHarness(t, func(o *Options) {
		cat := o.Catalog.(*fakeCatalog)
		for j := 0; j < 5; j++ {
			initialNew = append(initialNew, cat.titles[showKey(1, j)])
			updatedNew = append(updatedNew, cat.titles[showKey(2, j)])
			initialNetflix = append(initialNetflix, cat.titles[showKey(3, j)])
		}
		cols.rows["new-series"] = core.CollectionRow{
			CollectionID: "new-series",
			Hub:          core.Hub{ID: "collection.new-series", Title: "New Series", Type: core.TypeShow, Items: initialNew},
		}
		cols.rows["plugin:streaming/netflix"] = core.CollectionRow{
			CollectionID: "plugin:streaming/netflix",
			Hub:          core.Hub{ID: "plugin:streaming/netflix", Title: "Latest Netflix Shows", Type: core.TypeShow, Items: initialNetflix},
		}
		o.Collections = cols
	})
	ctx := t.Context()
	u := core.User{ID: 1, IsOwner: true}
	h.rebuild(u)

	newRow := prow(KindCollectionPrefix+"new-series", core.PlacementPinned, 1)
	netflixRow := prow("plugin:streaming/netflix", core.PlacementPinned, 2)
	page := rpage(libPage(2), newRow, netflixRow)
	page = mustSavePage(t, h.e, page)

	previewRowKeys := func(at time.Time, rowID string) []core.RatingKey {
		t.Helper()
		prev, err := h.e.PreviewPage(ctx, &u, page.Key, core.PagePreviewRequest{At: at})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range prev.Rows {
			if r.RowID == rowID && !r.Ghost {
				out := make([]core.RatingKey, 0, len(r.Items))
				for _, it := range r.Items {
					out = append(out, it.Key)
				}
				return out
			}
		}
		return nil
	}

	sectionRowKeys := func(at time.Time, hubSubstr string) []core.RatingKey {
		t.Helper()
		hc := hubContext(at, core.DeviceDesktop)
		hc.SectionID = 2
		hubs, err := h.e.SectionHubsFor(ctx, &u, core.TypeShow, hc, 12)
		if err != nil {
			t.Fatal(err)
		}
		for _, hub := range hubs {
			if hub.ID == hubSubstr || hub.Title == hubSubstr {
				out := make([]core.RatingKey, 0, len(hub.Items))
				for _, it := range hub.Items {
					out = append(out, it.Key)
				}
				return out
			}
		}
		return nil
	}

	titleKeys := func(ts []core.Title) []core.RatingKey {
		out := make([]core.RatingKey, 0, len(ts))
		for _, it := range ts {
			out = append(out, it.Key)
		}
		return out
	}
	awaitPublication := func() {
		if idle := h.e.BackgroundIdle(); idle != nil {
			<-idle
		}
	}
	publishOwnerRows := func(at time.Time) {
		t.Helper()
		_ = previewRowKeys(at, newRow.ID)
		awaitPublication()
	}

	// 1. Initial warm load populates both PreviewPage and SectionHubsFor.
	publishOwnerRows(testNow)
	if got := previewRowKeys(testNow, newRow.ID); !slices.Equal(got, titleKeys(initialNew)) {
		t.Fatalf("initial preview new-series = %v, want %v", got, titleKeys(initialNew))
	}
	if got := previewRowKeys(testNow, netflixRow.ID); !slices.Equal(got, titleKeys(initialNetflix)) {
		t.Fatalf("initial preview netflix = %v, want %v", got, titleKeys(initialNetflix))
	}
	if got := sectionRowKeys(testNow, "New Series"); !slices.Equal(got, titleKeys(initialNew)) {
		t.Fatalf("initial section new-series = %v, want %v", got, titleKeys(initialNew))
	}
	if got := sectionRowKeys(testNow, "Latest Netflix Shows"); !slices.Equal(got, titleKeys(initialNetflix)) {
		t.Fatalf("initial section netflix = %v, want %v", got, titleKeys(initialNetflix))
	}

	// 2. Hourly collection rebuild calls InvalidateOwnerRows() while a slow
	// fetch is blocked. Neither PreviewPage nor SectionHubsFor may go empty.
	blocked := make(chan struct{})
	release := sync.OnceFunc(func() { close(blocked) })
	defer release()
	cols.mu.Lock()
	cols.gate = blocked
	cols.mu.Unlock()
	refreshAt := testNow.Add(ownerRowsTTL + time.Minute)
	h.clock.Set(refreshAt)
	h.e.InvalidateOwnerRows()
	_ = previewRowKeys(testNow, newRow.ID)
	h.e.mu.Lock()
	refreshing := false
	for _, entry := range h.e.owner {
		refreshing = refreshing || entry.loading
	}
	h.e.mu.Unlock()
	if !refreshing {
		t.Fatal("fixture did not start a blocked owner-row refresh")
	}

	if got := previewRowKeys(testNow, newRow.ID); !slices.Equal(got, titleKeys(initialNew)) {
		t.Fatalf("preview new-series blanked during in-flight rebuild: %v", got)
	}
	if got := previewRowKeys(testNow, netflixRow.ID); !slices.Equal(got, titleKeys(initialNetflix)) {
		t.Fatalf("preview netflix blanked during in-flight rebuild: %v", got)
	}
	if got := sectionRowKeys(testNow, "New Series"); !slices.Equal(got, titleKeys(initialNew)) {
		t.Fatalf("section new-series blanked during in-flight rebuild: %v", got)
	}
	if got := sectionRowKeys(testNow, "Latest Netflix Shows"); !slices.Equal(got, titleKeys(initialNetflix)) {
		t.Fatalf("section netflix blanked during in-flight rebuild: %v", got)
	}
	release()
	awaitPublication()
	cols.mu.Lock()
	cols.gate = nil
	cols.mu.Unlock()

	// 3. Advance past ownerRowsTTL: new-series updates to fresh titles while
	// plugin:streaming/netflix fails transiently. new-series must update and
	// netflix must keep its last good titles instead of being overwritten!
	cols.mu.Lock()
	cols.rows["new-series"] = core.CollectionRow{
		CollectionID: "new-series",
		Hub:          core.Hub{ID: "collection.new-series", Title: "New Series", Type: core.TypeShow, Items: updatedNew},
	}
	cols.errs["plugin:streaming/netflix"] = errors.New("upstream timeout")
	cols.mu.Unlock()

	later := refreshAt.Add(ownerRowsTTL + time.Minute)
	h.clock.Set(later)
	h.e.InvalidateOwnerRows()
	publishOwnerRows(later)

	if got := previewRowKeys(later, newRow.ID); !slices.Equal(got, titleKeys(updatedNew)) {
		t.Fatalf("updated new-series not applied: got %v, want %v", got, titleKeys(updatedNew))
	}
	if got := previewRowKeys(later, netflixRow.ID); !slices.Equal(got, titleKeys(initialNetflix)) {
		t.Fatalf("transient error wiped netflix row: got %v, want %v", got, titleKeys(initialNetflix))
	}
	if got := sectionRowKeys(later, "Latest Netflix Shows"); !slices.Equal(got, titleKeys(initialNetflix)) {
		t.Fatalf("transient error wiped section netflix row: got %v, want %v", got, titleKeys(initialNetflix))
	}

	// 4. Empty (nil, nil) plugin list snapshot also keeps previous good titles.
	cols.mu.Lock()
	delete(cols.errs, "plugin:streaming/netflix")
	cols.nils["plugin:streaming/netflix"] = true
	cols.mu.Unlock()
	later2 := later.Add(ownerRowsTTL + time.Minute)
	h.clock.Set(later2)
	h.e.InvalidateOwnerRows()
	publishOwnerRows(later2)

	if got := previewRowKeys(later2, netflixRow.ID); !slices.Equal(got, titleKeys(initialNetflix)) {
		t.Fatalf("empty plugin list read wiped netflix row: got %v, want %v", got, titleKeys(initialNetflix))
	}

	// 5. Genuinely deleted collection (core.ErrNotFound) is removed immediately.
	cols.mu.Lock()
	delete(cols.rows, "new-series")
	delete(cols.nils, "plugin:streaming/netflix")
	cols.mu.Unlock()
	h.clock.Set(later2.Add(ownerRowsTTL + time.Minute))
	h.e.InvalidateOwnerRows()
	publishOwnerRows(later2)

	if got := sectionRowKeys(later2, "New Series"); len(got) != 0 {
		t.Fatalf("deleted collection persisted after ErrNotFound: %v", got)
	}
	if got := sectionRowKeys(later2, "Latest Netflix Shows"); !slices.Equal(got, titleKeys(initialNetflix)) {
		t.Fatalf("surviving sibling row lost when collection deleted: %v", got)
	}
}

// Issue #1304: when a model rebuild encounters an upstream list error (e.g.
// Catalog.List failing while refreshing Airing Today or Trending), the rebuilt
// model must keep the previous good discovery rows until a fresh result
// replaces them.
func TestDegradedModelRebuildKeepsLastGoodDiscoveryRows(t *testing.T) {
	var cat *fakeCatalog
	h := newHarness(t, func(o *Options) {
		cat = o.Catalog.(*fakeCatalog)
		var airing, trending []core.Title
		for j := 0; j < 6; j++ {
			airing = append(airing, cat.titles[showKey(1, j)])
			trending = append(trending, cat.titles[showKey(2, j)])
		}
		airingKeys := make([]core.RatingKey, 0, len(airing))
		for _, it := range airing {
			airingKeys = append(airingKeys, it.Key)
		}
		trendingKeys := make([]core.RatingKey, 0, len(trending))
		for _, it := range trending {
			trendingKeys = append(trendingKeys, it.Key)
		}
		cat.lists["airing_today:show"] = airingKeys
		cat.lists["trending_day:show"] = trendingKeys
		cat.lists["trending_week:show"] = trendingKeys
		o.MinRowItems = -1
	})
	ctx := t.Context()
	u := core.User{ID: 1, IsOwner: true}
	h.rebuild(u)

	airingRow := prow(KindAiringToday, core.PlacementPinned, 1)
	trendingRow := prow(KindTrending, core.PlacementPinned, 2)
	page := mustSavePage(t, h.e, rpage(libPage(2), airingRow, trendingRow))

	checkRows := func(at time.Time, wantFirstAiring core.RatingKey) {
		t.Helper()
		prev, err := h.e.PreviewPage(ctx, &u, page.Key, core.PagePreviewRequest{At: at})
		if err != nil {
			t.Fatal(err)
		}
		var gotAiring, gotTrending []core.RatingKey
		for _, r := range prev.Rows {
			if r.Ghost {
				continue
			}
			switch r.RowID {
			case airingRow.ID:
				for _, it := range r.Items {
					gotAiring = append(gotAiring, it.Key)
				}
			case trendingRow.ID:
				for _, it := range r.Items {
					gotTrending = append(gotTrending, it.Key)
				}
			}
		}
		if len(gotAiring) == 0 || len(gotTrending) == 0 {
			t.Fatalf("rows went empty: airing=%v trending=%v", gotAiring, gotTrending)
		}
		if !slices.Contains(gotAiring, wantFirstAiring) {
			t.Fatalf("airing keys = %v, want %v present", gotAiring, wantFirstAiring)
		}
	}

	checkRows(testNow, showKey(1, 0))

	// Degraded rebuild: Catalog.List errors. Previous discovery rows must survive.
	cat.dataMu.Lock()
	cat.listErr = errors.New("tmdb 503")
	cat.dataMu.Unlock()
	later := testNow.Add(4 * time.Hour)
	h.clock.Set(later)
	if err := h.e.Rebuild(ctx, &u); err != nil {
		t.Fatal(err)
	}
	checkRows(later, showKey(1, 0))

	// Recovery rebuild with replacement titles replaces the preserved rows.
	var replacement []core.RatingKey
	for j := 0; j < 6; j++ {
		replacement = append(replacement, showKey(4, j))
	}
	cat.dataMu.Lock()
	cat.listErr = nil
	cat.lists["airing_today:show"] = replacement
	cat.dataMu.Unlock()
	later2 := later.Add(4 * time.Hour)
	h.clock.Set(later2)
	if err := h.e.Rebuild(ctx, &u); err != nil {
		t.Fatal(err)
	}
	checkRows(later2, showKey(4, 0))
}

// Rows of collections are read again every few minutes behind a page that shows them.
// That moves the version of all screens only when a row has changed.
func TestOwnerRowsReadAgainMoveTheVersionOnlyWhenTheyDiffer(t *testing.T) {
	cols := &scriptedCollections{rows: map[string]core.CollectionRow{}}
	var first, second []core.Title
	h := newHarness(t, func(o *Options) {
		cat := o.Catalog.(*fakeCatalog)
		for j := range 5 {
			first, second = append(first, cat.titles[showKey(1, j)]), append(second, cat.titles[showKey(2, j)])
		}
		cols.rows["mine"] = core.CollectionRow{CollectionID: "mine", Hub: core.Hub{ID: "collection.mine", Title: "Mine", Type: core.TypeShow, Items: first}}
		o.Collections = cols
	})
	u := core.User{ID: 1, IsOwner: true}
	h.rebuild(u)
	mustSavePage(t, h.e, rpage(libPage(2), prow(KindCollectionPrefix+"mine", core.PlacementPinned, 1)))
	at := testNow
	open := func() uint64 {
		t.Helper()
		for range 2 { // the first reads the rows behind it, the second shows them
			at = at.Add(ownerRowsTTL + time.Minute)
			h.clock.Set(at)
			hc := hubContext(at, core.DeviceDesktop)
			hc.SectionID = 2
			if _, err := h.e.SectionHubsFor(t.Context(), &u, core.TypeShow, hc, 12); err != nil {
				t.Fatal(err)
			}
			if idle := h.e.BackgroundIdle(); idle != nil {
				<-idle
			}
		}
		return h.e.LayoutVersion()
	}
	open()
	version := open()
	if got := open(); got != version {
		t.Errorf("version %d after the same rows, want %d", got, version)
	}
	cols.mu.Lock()
	row := cols.rows["mine"]
	row.Hub.Items = second
	cols.rows["mine"] = row
	cols.mu.Unlock()
	if got := open(); got == version {
		t.Error("the version stands although the row has other titles")
	}
}
