package personalize

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
)

// holdGenerator makes a generator wait until release is closed.
func holdGenerator(t *testing.T, kind string) (release chan struct{}) {
	t.Helper()
	release = make(chan struct{})
	i := slices.IndexFunc(generators, func(g generator) bool { return g.kind == kind })
	run := generators[i].run
	generators[i].run = func(b *builder) []*candRow {
		<-release
		return run(b)
	}
	t.Cleanup(func() { generators[i].run = run })
	return release
}

// After an update from a release that stored no recommendations there is no
// model at all. The first Home waits for the quick rows and says that more
// come; once the model is whole, Home has all of them.
func TestFirstHomeWithoutAnyModel(t *testing.T) {
	release := holdGenerator(t, KindShowcase)
	h := newHarness(t, func(o *Options) { o.FirstModelWait = time.Minute })
	u := core.User{ID: 9, Username: "new"}
	home := func() (ids []string, pending bool) {
		ctx := core.WithHomeWorkPending(context.Background(), func() { pending = true })
		hubs, err := h.e.HomeHubsFor(ctx, &u, hubContext(testNow, core.DeviceTV), 12)
		if err != nil {
			t.Fatal(err)
		}
		for _, hub := range hubs {
			ids = append(ids, hub.ID)
		}
		return ids, pending
	}
	showcase := func(id string) bool { return strings.HasPrefix(id, "home.showcase.") }

	first, pending := home()
	if !slices.Contains(first, "home.top10.today") || slices.ContainsFunc(first, showcase) || !pending {
		t.Fatalf("first Home: %v, pending %v; want the quick rows, marked unfinished", first, pending)
	}
	shared := h.e.ensureModel(genericID)
	close(release)
	<-shared.done
	if shared.err != nil {
		t.Fatal(shared.err)
	}
	whole, pending := home()
	if !slices.ContainsFunc(whole, showcase) || pending {
		t.Fatalf("Home with the whole model: %v, pending %v", whole, pending)
	}
	var stored int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM home_published WHERE kind=? AND scope=?`, modelOutputKind, modelOutputScope(genericID)).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("%d shared models stored: %v", stored, err)
	}
}

// slowCharts is a catalogue whose provider does not answer. It reports every
// read of the first pass that could leave the stored titles.
type slowCharts struct {
	*fakeCatalog
	t       *testing.T
	release <-chan struct{}
	asked   chan struct{}
	once    sync.Once
}

func (c *slowCharts) outside(ctx context.Context, what string) {
	if core.LocalResponse(ctx) {
		c.t.Errorf("the first pass asked for %s", what)
	}
}

func (c *slowCharts) BuildList(ctx context.Context, list string, t core.MediaType, limit int) ([]core.Title, error) {
	c.outside(ctx, list)
	c.once.Do(func() { close(c.asked) })
	select {
	case <-c.release:
		return c.fakeCatalog.List(ctx, list, t, limit)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *slowCharts) List(ctx context.Context, list string, t core.MediaType, limit int) ([]core.Title, error) {
	c.outside(ctx, list)
	return c.fakeCatalog.List(ctx, list, t, limit)
}

func (c *slowCharts) Similar(ctx context.Context, key core.RatingKey, limit int) ([]core.Title, error) {
	c.outside(ctx, "similar titles")
	return c.fakeCatalog.Similar(ctx, key, limit)
}

func (c *slowCharts) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	c.outside(ctx, "a title's details")
	return c.fakeCatalog.Get(ctx, key)
}

func (c *slowCharts) Children(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	c.outside(ctx, "seasons")
	return c.fakeCatalog.Children(ctx, key)
}

func (c *slowCharts) Collection(ctx context.Context, id int64) (string, []core.Title, error) {
	c.outside(ctx, "a collection")
	return c.fakeCatalog.Collection(ctx, id)
}

// The first Home does not wait for charts, whether they are slow or never come.
// An app that keeps its list is given the first rows as one; the others are told
// that more follows. The charts are in the model that follows.
func TestFirstHomeDoesNotWaitForCharts(t *testing.T) {
	for _, kept := range []bool{false, true} {
		release := make(chan struct{})
		charts := &slowCharts{t: t, release: release, asked: make(chan struct{})}
		h := newHarness(t, func(o *Options) {
			o.FirstModelWait, o.SourceTimeout = time.Minute, time.Hour
			charts.fakeCatalog = o.Catalog.(*fakeCatalog)
			o.Catalog = charts
		})
		u := core.User{ID: 9, Username: "new"}
		home := func() (ids []string, pending bool) {
			ctx := core.WithHomeWorkPending(context.Background(), func() { pending = true })
			if kept {
				ctx = core.WithKeptHome(ctx)
			}
			hubs, err := h.e.HomeHubsFor(ctx, &u, hubContext(testNow, core.DeviceTV), 12)
			if err != nil {
				t.Fatal(err)
			}
			for _, hub := range hubs {
				ids = append(ids, hub.ID)
			}
			return ids, pending
		}
		first, pending := home()
		if len(first) < 3 || !slices.Contains(first, "home.top10.today") || pending == kept {
			t.Fatalf("kept %t: first Home %v, pending %v", kept, first, pending)
		}
		<-charts.asked // the second pass waits for them now
		var stored int
		if err := h.db.QueryRow(`SELECT COUNT(*) FROM home_published WHERE kind=? AND scope=?`, modelOutputKind, modelOutputScope(genericID)).Scan(&stored); err != nil || stored != 0 {
			t.Fatalf("kept %t: %d first models stored: %v", kept, stored, err)
		}
		shared := h.e.ensureModel(genericID)
		close(release)
		<-shared.done
		if whole, pending := home(); len(whole) <= len(first) || pending || shared.err != nil {
			t.Fatalf("kept %t: Home with the charts %v, pending %v, %v", kept, whole, pending, shared.err)
		}
	}
}

// A build that takes longer than Home may wait does not hold Home up.
func TestFirstHomeGivesUpOnASlowModel(t *testing.T) {
	release := holdGenerator(t, KindTop10Today)
	h := newHarness(t, func(o *Options) { o.FirstModelWait = time.Millisecond })
	defer close(release)
	pending := false
	ctx := core.WithHomeWorkPending(context.Background(), func() { pending = true })
	if _, err := h.e.HomeHubsFor(ctx, &core.User{ID: 9}, hubContext(testNow, core.DeviceTV), 12); err != nil || !pending {
		t.Fatalf("Home without a model: pending %v, %v", pending, err)
	}
}

// A page whose wait ends before the first rows are all there gets those that
// are, and later pages get the rest.
func TestFirstHomeTakesTheRowsThatAreReady(t *testing.T) {
	release := holdGenerator(t, KindPopular)
	h := newHarness(t, func(o *Options) { o.FirstModelWait = time.Millisecond })
	u := core.User{ID: 9}
	home := func(kept bool) (rows int, pending bool) {
		ctx := core.WithHomeWorkPending(context.Background(), func() { pending = true })
		if kept {
			ctx = core.WithKeptHome(ctx)
		}
		hubs, err := h.e.HomeHubsFor(ctx, &u, hubContext(testNow, core.DeviceTV), 12)
		if err != nil {
			t.Fatal(err)
		}
		return len(hubs), pending
	}
	home(false)
	shared := h.e.ensureModel(genericID)
	for ready := false; !ready; { // the rows before the one that is held
		h.e.mu.Lock()
		ready = h.e.firstRows != nil && slices.ContainsFunc(h.e.firstRows.rows, func(row *candRow) bool { return row.kind == KindTopRated })
		h.e.mu.Unlock()
	}
	some, pending := home(false)
	if _, kept := home(true); some < 2 || !pending || !kept {
		t.Fatalf("%d rows while the others are built, pending %v, for an app that keeps its list %v", some, pending, kept)
	}
	close(release)
	<-shared.done
	if all, _ := home(false); all <= some || shared.err != nil {
		t.Fatalf("%d rows with the whole model, %d before, %v", all, some, shared.err)
	}
}

// The start builds the shared model when none was ever stored, and only then.
// Its first rows do not wait until Ether listens.
func TestStartBuildsAMissingSharedModel(t *testing.T) {
	ready := make(chan struct{})
	h := newHarness(t, func(o *Options) {
		o.Ready = ready
		o.SharedSectionGateRevisions = func(context.Context) ([2]string, error) {
			select {
			case <-ready:
				return [2]string{"movies", "shows"}, nil
			default:
				return [2]string{}, nil // as before the release check is built
			}
		}
	})
	asked := func(e *Engine) (*flight, bool) {
		e.ReadAhead(9)
		e.mu.Lock()
		ahead := e.ahead[genericID]
		e.mu.Unlock()
		if ahead != nil { // else the build it began has it already
			<-ahead.done
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.flights[genericID], e.flights[genericID] != nil || e.models[genericID] != nil
	}
	building, ok := asked(h.e)
	if !ok {
		t.Fatal("nobody builds the first shared model")
	}
	<-h.e.firstModel
	close(ready)
	if building != nil {
		<-building.done
	}
	h.e.mu.Lock()
	gate := h.e.models[genericID].sharedGate
	h.e.mu.Unlock()
	if gate[0] != "movies" {
		t.Errorf("the whole model has the release check of the start: %q", gate)
	}
	opts := h.e.opts
	again, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if _, ok := asked(again); ok {
		t.Fatal("a stored shared model was built again at the start")
	}
}

// The whole model can come in the same clock minute as the first one. A viewer
// whose model was chosen for that minute sees it at once all the same.
func TestWholeModelInTheMinuteOfTheFirst(t *testing.T) {
	for _, correction := range []bool{false, true} {
		h := newHarness(t, func(o *Options) { o.FirstModelWait = time.Minute })
		u := core.User{ID: 9, Username: "new"}
		// The viewer's own build is not held, only the shared one.
		release := make(chan struct{})
		i := slices.IndexFunc(generators, func(g generator) bool { return g.kind == KindShowcase })
		run := generators[i].run
		generators[i].run = func(b *builder) []*candRow {
			if b.generic {
				<-release
			}
			return run(b)
		}
		home := func() (showcase, pending bool) {
			ctx := core.WithHomeWorkPending(context.Background(), func() { pending = true })
			hubs, err := h.e.HomeHubsFor(ctx, &u, hubContext(testNow, core.DeviceTV), 12)
			if err != nil {
				t.Fatal(err)
			}
			return slices.ContainsFunc(hubs, func(hub core.Hub) bool { return strings.HasPrefix(hub.ID, "home.showcase.") }), pending
		}
		home()
		<-h.e.ensureModel(u.ID).done
		if correction {
			// A correction is being built: the page uses the shared model.
			h.e.mu.Lock()
			h.e.flights[u.ID] = &flight{done: make(chan struct{}), fresh: true, started: true}
			h.e.mu.Unlock()
		}
		if _, pending := home(); !pending {
			t.Fatalf("correction %v: Home on a first model is not marked unfinished", correction)
		}
		shared := h.e.ensureModel(genericID)
		close(release)
		<-shared.done
		showcase, pending := home()
		if pending || correction && !showcase || strings.Contains(h.e.PageListingRevision(u.ID, testNow), ".first") {
			t.Errorf("correction %v, whole model in the same minute: showcase %v, pending %v, revision %s", correction, showcase, pending, h.e.PageListingRevision(u.ID, testNow))
		}
		h.e.mu.Lock()
		if correction {
			delete(h.e.flights, u.ID)
		}
		h.e.mu.Unlock()
		generators[i].run = run
	}
}

// emptyServer is a new server's catalogue: only what its provider sends is
// there, and nothing is stored that a first pass could use.
type emptyServer struct{ *fakeCatalog }

func (c emptyServer) Browse(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	if core.LocalResponse(ctx) {
		return core.Page{}, nil
	}
	return c.fakeCatalog.Browse(ctx, q)
}

func (c emptyServer) List(ctx context.Context, list string, t core.MediaType, limit int) ([]core.Title, error) {
	if core.LocalResponse(ctx) {
		return nil, nil
	}
	return c.fakeCatalog.List(ctx, list, t, limit)
}

// A new server has nothing to make first rows of. The rows of the build that
// follows are shown as they are ready: they only get more, none is there twice,
// and a viewer's limits hold for each. An app that keeps its list is told to
// come back while there are only a few.
func TestFirstHomeOfANewServerGrows(t *testing.T) {
	step, own := make(chan struct{}), make(chan struct{})
	kept := slices.Clone(generators)
	t.Cleanup(func() { copy(generators, kept) })
	for i := range generators {
		run := kept[i].run
		generators[i].run = func(b *builder) []*candRow {
			switch {
			case b.stored:
			case b.generic:
				<-step
			default:
				<-own // a viewer's own rows, which would make their Home whole
			}
			return run(b)
		}
	}
	h := newHarness(t, func(o *Options) {
		o.FirstModelWait = time.Millisecond
		o.Catalog = emptyServer{o.Catalog.(*fakeCatalog)}
	})
	u, child := core.User{ID: 9, Username: "new"}, core.User{ID: 10, Username: "child", MaxContentRating: "PG"}
	home := func(u *core.User) (ids []string, pending bool) {
		ctx := core.WithKeptHome(core.WithHomeWorkPending(context.Background(), func() { pending = true }))
		hubs, err := h.e.HomeHubsFor(ctx, u, hubContext(testNow, core.DeviceTV), 12)
		if err != nil {
			t.Fatal(err)
		}
		for _, hub := range hubs {
			if slices.Contains(ids, hub.ID) {
				t.Errorf("%s is there twice", hub.ID)
			}
			ids = append(ids, hub.ID)
			for _, item := range hub.Items {
				if !contentrating.Allowed(item.ContentRating, u.MaxContentRating) {
					t.Errorf("%s shows the child %q", hub.ID, item.Title)
				}
			}
		}
		return ids, pending
	}
	home(&u)
	shared := h.e.ensureModel(genericID)
	filled := func() int {
		h.e.mu.Lock()
		defer h.e.mu.Unlock()
		if m := h.e.models[genericID]; m != nil {
			n := 0
			for _, row := range m.rows {
				if !candRowEmpty(row) {
					n++
				}
			}
			return n
		}
		return 0
	}
	shown, most := 0, 0
	for range generators {
		if n := filled(); n > most {
			most = n
			ids, pending := home(&u)
			home(&child)
			if len(ids) < shown {
				t.Errorf("Home went from %d rows to %v", shown, ids)
			}
			shown = len(ids)
			if n < firstHomeRows && !pending {
				t.Errorf("an app keeps %v as its Home", ids)
			}
		}
		step <- struct{}{}
	}
	<-shared.done
	whole, pending := home(&u)
	close(own)
	if shared.err != nil || pending || most < firstHomeRows || len(whole) < shown {
		t.Errorf("whole Home %v, pending %v, %d rows before it was whole, %v", whole, pending, most, shared.err)
	}
	var stored int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM home_published WHERE kind=? AND scope=?`, modelOutputKind, modelOutputScope(genericID)).Scan(&stored); err != nil || stored != 1 {
		t.Errorf("%d shared models stored: %v", stored, err)
	}
}

// newServerRows replaces the generators by one that gives rows of real kinds:
// the draft has 15 rows of one title, the shared model full rows of the first
// 12 kinds, and a viewer's own full rows of as many kinds as own says for each
// of its builds.
func newServerRows(t *testing.T, wait time.Duration, own func(build int32) int, before func(b *builder)) (*harness, *atomic.Int32) {
	t.Helper()
	kinds := []string{KindTrending, KindPopular, KindTopRated, KindNewReleases, KindAcclaimed, KindHiddenGems, KindOccasion, KindEra, KindStudio, KindWorld, KindFranchise, KindShortOnTime, KindTopGenre, KindDifferent, KindComfort}
	builds := new(atomic.Int32)
	kept := generators
	t.Cleanup(func() { generators = kept })
	generators = []generator{{KindAcclaimed, func(b *builder) []*candRow {
		before(b)
		n, titles := 12, 12
		switch {
		case b.stored:
			n, titles = 15, 1
		case !b.generic:
			n = own(builds.Add(1))
		}
		var rows []*candRow
		for i, kind := range kinds[:n] {
			var items []candItem
			for j := range titles {
				items = append(items, candItem{t: core.Title{Key: core.MovieKey(int64(2000 + i*100 + j)), Type: core.TypeMovie, Title: "Film", Year: 2020, Rating: 7, VoteCount: 5000}, base: 1, qual: 0.7})
			}
			rows = append(rows, newRow(kind, kind, kind, "", items))
		}
		return rows
	}}}
	h := newHarness(t, func(o *Options) { o.MinRowItems, o.FirstModelWait = minRowItems, wait })
	h.e.mu.Lock()
	h.e.users[9], h.e.firstViewer = core.User{ID: 9}, 9
	h.e.mu.Unlock()
	return h, builds
}

func (h *harness) homeRows(t *testing.T, kept bool) (rows int, pending bool) {
	t.Helper()
	ctx := core.WithHomeWorkPending(context.Background(), func() { pending = true })
	if kept {
		ctx = core.WithKeptHome(ctx)
	}
	hubs, err := h.e.HomeHubsFor(ctx, &core.User{ID: 9}, hubContext(testNow, core.DeviceTV), 12)
	if err != nil {
		t.Fatal(err)
	}
	for _, hub := range hubs {
		if len(hub.Items) >= shownRowTitles {
			rows++
		}
	}
	return rows, pending
}

// The viewer's own first model was ready a moment after the shared one and had
// fewer rows, and they vanished from the screen. It is made again instead, and
// as long as it has fewer rows the shared Home stays, but not for ever.
func TestThinFirstModelTakesNoRowsAway(t *testing.T) {
	for _, tc := range []struct {
		name   string
		own    []int // rows of each build
		models []bool
	}{
		{"as on the new server", []int{4, 12}, []bool{true}},
		{"a good start", []int{12}, []bool{true}},
		{"more than the shared one", []int{15}, []bool{true}},
		{"always fewer", []int{4, 4, 4, 4, 4, 4}, []bool{false, false, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sharedDone := make(chan struct{})
			h, builds := newServerRows(t, time.Millisecond, func(build int32) int { return tc.own[min(int(build), len(tc.own))-1] }, func(b *builder) {
				if !b.generic {
					<-sharedDone
				}
			})
			mine := h.e.ensureModel(9)
			<-h.e.ensureModel(genericID).done
			before, _ := h.homeRows(t, false)
			close(sharedDone)
			for try, installed := range tc.models {
				if try > 0 {
					h.e.mu.Lock()
					delete(h.e.modelRetries, 9) // the minute is over
					h.e.mu.Unlock()
					mine = h.e.ensureModel(9)
				}
				<-mine.done
				h.e.mu.Lock()
				own := h.e.models[9]
				h.e.mu.Unlock()
				if (own != nil) != installed {
					t.Fatalf("try %d: own model %v (%v), want %v", try, own != nil, mine.err, installed)
				}
				if after, _ := h.homeRows(t, false); after < before && tc.name != "always fewer" || before < firstHomeRows {
					t.Errorf("try %d: %d rows, %d before", try, after, before)
				}
			}
			if int(builds.Load()) != len(tc.own) {
				t.Errorf("%d builds, want %d", builds.Load(), len(tc.own))
			}
		})
	}
}

// An own model that was finished before the shared one was whole is made again
// once that is.
func TestThinFirstModelIsRefilled(t *testing.T) {
	own := make(chan struct{})
	h, _ := newServerRows(t, time.Millisecond, func(build int32) int {
		if build == 1 {
			return 0
		}
		return 12
	}, func(b *builder) {
		if b.generic && !b.stored {
			<-own
		}
	})
	shared, mine := h.e.ensureModel(genericID), h.e.ensureModel(9)
	<-mine.done
	close(own)
	<-shared.done
	<-h.e.ensureModel(9).done
	h.e.mu.Lock()
	m := h.e.models[9]
	h.e.mu.Unlock()
	if m == nil || len(m.rows) != 12 {
		t.Errorf("own model %v", m)
	}
}

// Somebody with a taste of their own may well have fewer rows.
func TestOwnTasteMayHaveFewerRows(t *testing.T) {
	h, builds := newServerRows(t, time.Millisecond, func(int32) int { return 12 }, func(*builder) {})
	<-h.e.ensureModel(genericID).done
	m := &userModel{taste: &Taste{Evidence: make([]Evidence, 1)}}
	if got, err := h.e.fillFirstModel(t.Context(), core.User{ID: 9}, m); got != m || err != nil || builds.Load() != 0 {
		t.Errorf("a model with a taste was made again (%d builds, %v)", builds.Load(), err)
	}
}

// Fifteen rows of one title are not a Home. An app that keeps its list is told
// that it is unfinished until the real rows are there.
func TestDraftOfThinRowsIsUnfinished(t *testing.T) {
	whole := make(chan struct{})
	h, _ := newServerRows(t, time.Millisecond, func(int32) int { return 12 }, func(b *builder) {
		if !b.stored {
			<-whole
		}
	})
	shared := h.e.ensureModel(genericID)
	for drafted := false; !drafted; runtime.Gosched() {
		h.e.mu.Lock()
		drafted = h.e.models[genericID] != nil
		h.e.mu.Unlock()
	}
	if rows, pending := h.homeRows(t, true); rows >= firstHomeRows || !pending {
		t.Errorf("an app keeps %d rows as its Home, pending %v", rows, pending)
	}
	select {
	case <-h.e.firstModel:
		t.Error("pages stop waiting for more rows")
	default:
	}
	close(whole)
	<-shared.done
	if rows, pending := h.homeRows(t, true); rows < firstHomeRows || pending {
		t.Errorf("whole Home: %d rows, pending %v", rows, pending)
	}
}

// A child opens Home while their own recommendations are still being built. The shared
// rows hold what a grown-up may see, and next to nothing would be left of them. The titles
// that are stored give rows of their own at once.
func TestViewerWithLimitsGetsRowsOfTheirOwnAtOnce(t *testing.T) {
	whole := make(chan struct{})
	h, _ := newServerRows(t, 5*time.Second, func(int32) int { return 12 }, func(b *builder) {
		if !b.generic && !b.stored {
			<-whole
		}
	})
	made := generators[0].run
	generators[0].run = func(b *builder) []*candRow {
		rows := made(b)
		if b.stored && !b.generic {
			for i, row := range rows {
				var items []candItem
				for j := range 12 {
					items = append(items, candItem{t: core.Title{Key: core.MovieKey(int64(9000 + i*100 + j)), Type: core.TypeMovie, Title: "Theirs", ContentRating: "PG", Year: 2020, Rating: 7, VoteCount: 5000}, base: 1, qual: 0.7})
				}
				rows[i] = newRow(row.kind, row.kind, row.kind, "", items)
			}
		}
		return rows
	}
	<-h.e.ensureModel(genericID).done
	open := func(user core.User) (theirs, others int, pending, later bool) {
		t.Helper()
		ctx := core.WithHomeWorkLater(core.WithHomeWorkPending(t.Context(), func() { pending = true }), func() { later = true })
		hubs, err := h.e.HomeHubsFor(ctx, &user, hubContext(testNow, core.DeviceTV), 12)
		if err != nil {
			t.Fatal(err)
		}
		for _, hub := range hubs {
			if len(hub.Items) >= shownRowTitles && hub.Items[0].Title == "Theirs" {
				theirs++
			} else {
				others++
			}
		}
		return theirs, others, pending, later
	}
	child := core.User{ID: 11, MaxContentRating: "PG"}
	for range 2 {
		if theirs, others, pending, later := open(child); theirs < firstHomeRows || others != 0 || !pending || !later {
			t.Errorf("the child has %d rows of their own and %d others, pending %t, later %t", theirs, others, pending, later)
		}
	}
	if theirs, others, _, _ := open(core.User{ID: 12}); theirs != 0 || others < firstHomeRows {
		t.Errorf("a viewer without limits has %d quick rows and %d shared ones", theirs, others)
	}
	f := h.e.ensureModel(child.ID)
	close(whole)
	<-f.done
	h.e.mu.Lock()
	m, own := h.e.models[child.ID], h.e.ownRows[child.ID]
	h.e.mu.Unlock()
	if m == nil || m.first || own != nil {
		t.Errorf("their model %v, the quick rows %v", m, own)
	}
	if theirs, _, pending, _ := open(child); theirs != 0 || pending {
		t.Errorf("with their model: %d quick rows, pending %t", theirs, pending)
	}
}

// The quick rows take longer than anybody waits, and a page asks for each library by
// itself. All its questions wait once. And after an update everybody with limits needs
// such rows: two are made at a time, and the others are full at the next opening.
func TestQuickRowsAreWaitedForOnceAndMadeTwoAtATime(t *testing.T) {
	const wait = 300 * time.Millisecond
	stuck := make(chan struct{})
	var now, most atomic.Int32
	h, _ := newServerRows(t, wait, func(int32) int { return 12 }, func(b *builder) {
		if b.generic {
			return
		}
		if !b.stored {
			<-stuck // their whole model would take the place of the shared rows
			return
		}
		n := now.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		<-stuck
		now.Add(-1)
	})
	<-h.e.ensureModel(genericID).done
	open := func(ctx context.Context, user core.User) (later bool) {
		_, err := h.e.HomeHubsFor(core.WithHomeWorkLater(ctx, func() { later = true }), &user, hubContext(testNow, core.DeviceTV), 12)
		if err != nil {
			t.Error(err)
		}
		return later
	}
	friend := func(i int) core.User { return core.User{ID: int64(100 + i), AllowedLibraries: []core.LibraryID{1}} }
	start := time.Now()
	for range 5 {
		if !open(t.Context(), friend(0)) {
			t.Error("the shared rows count as theirs")
		}
	}
	if took := time.Since(start); took < wait || took > 2*wait+time.Second {
		t.Errorf("five questions waited %v, want %v in all", took, wait)
	}
	var friends sync.WaitGroup
	for i := range 20 {
		friends.Go(func() { open(t.Context(), friend(i)) })
	}
	friends.Wait()
	h.e.mu.Lock()
	making, line := h.e.ownRowsMade, len(h.e.ownRowsLine)
	h.e.mu.Unlock()
	if making != ownRowsAtOnce || line != 20-ownRowsAtOnce {
		t.Errorf("%d are made and %d stand in line", making, line)
	}
	close(stuck)
	for i := range 20 {
		h.e.mu.Lock()
		own := h.e.ownRows[friend(i).ID]
		h.e.mu.Unlock()
		if own != nil {
			<-own.done
		}
	}
	if most.Load() > ownRowsAtOnce {
		t.Errorf("%d were made at the same time", most.Load())
	}
	// Their limits change: rows chosen with the old ones are of no use.
	h.e.mu.Lock()
	before := h.e.ownRows[friend(0).ID]
	h.e.mu.Unlock()
	changed := friend(0)
	changed.MaxContentRating = "PG"
	open(t.Context(), changed)
	h.e.mu.Lock()
	after := h.e.ownRows[changed.ID]
	h.e.mu.Unlock()
	if before != nil && (after == before || after != nil && after.limits != viewerLimits(changed)) {
		t.Error("the rows are still those of the old limits")
	}
}

// The quick rows of a viewer take no row off the screen: what they lack comes from the
// shared model, thin or not.
func TestQuickRowsTakeNoRowAway(t *testing.T) {
	row := func(kind, id string, titles int) *candRow {
		var items []candItem
		for i := range titles {
			items = append(items, candItem{t: core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: id}})
		}
		return newRow(kind, id, id, "", items)
	}
	shared := &userModel{generic: true, rows: []*candRow{
		row(KindTrending, "trending", 3), row(KindTopGenre, "action", 3), row(KindTopGenre, "horror", 3), row(KindEra, "eighties", 3), row(KindEra, "nineties", 3), row(KindStudio, "studio", 3)}}
	own := &ownRows{model: &userModel{first: true, rows: []*candRow{
		row(KindBecause, "because", 12), row(KindTrending, "trending", 12), row(KindEra, "nineties", 12), row(KindStudio, "studio", 0)}}}
	var got []string
	for _, r := range own.with(shared).rows {
		got = append(got, fmt.Sprint(r.id, " ", len(r.items)))
	}
	if want := []string{"trending 12", "action 3", "horror 3", "nineties 12", "eighties 3", "studio 3", "because 12"}; !slices.Equal(got, want) {
		t.Errorf("rows %q, want %q", got, want)
	}
	if first, second := own.with(shared), own.with(shared); first != second {
		t.Error("two questions of one page have different rows")
	}
	if len(own.with(nil).rows) != 4 {
		t.Error("without a shared model the quick rows are all there is")
	}
}
