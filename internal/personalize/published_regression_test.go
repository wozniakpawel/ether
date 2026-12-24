package personalize

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func samplePublication(viewerID int64, at time.Time, title string) *userModel {
	card := core.Title{
		Key: core.MovieKey(3), Title: title, Type: core.TypeMovie, LibraryID: 19,
		ThumbPath: "/wide.jpg", EnforcementRating: "PG",
		KindPresentation: &core.KindTitlePresentation{
			ViewerActions: &[]string{},
			DetailFacts:   &[]core.KindDetailFact{{Field: "edition", Label: "Edition", Value: "First"}},
		},
	}
	return &userModel{
		builtAt: at, publishedInputAt: at, taste: &Taste{UserID: viewerID, BuiltAt: at},
		rows: []*candRow{{id: "sample", items: []candItem{{t: card}}}},
	}
}

func TestOlderModelRefreshWaitsForUpgrade(t *testing.T) {
	ctx := t.Context()
	url, pg := store.NewTestPostgresTarget(t)
	opts := store.Options{URL: url, DataDir: t.TempDir(), Logger: quietLogger()}
	if !pg {
		legacy := store.WithMigrationCeiling(ctx, map[string]int{"state_watch_played": 0})
		db, _, err := store.OpenWith(legacy, opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		opts.OnlineUpgrade = true
	}
	db, _, err := store.OpenWith(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	finish := store.TrackUpgradeWork(db)
	defer finish()
	if !store.UpgradeProgress(ctx, db).Pending() {
		t.Fatal("no pending upgrade")
	}
	// Hold the worker so a premature request cannot escape observation.
	e, err := New(Options{DB: db, Catalog: newFakeCatalog(testNow), Ready: make(chan struct{}), RefreshEvery: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	viewer := &core.User{ID: 7}
	model := samplePublication(viewer.ID, e.now(), "Saved")
	if _, err := e.publishRecommendationModel(ctx, viewer.ID, model, nil); err != nil {
		t.Fatal(err)
	}
	if served := e.readyViewerModel(ctx, viewer); served == nil || len(served.rows) != 1 || e.BackgroundBusy() != 0 {
		t.Fatal("expected the saved rows without a rebuild during upgrade")
	}
	finish()
	if !pg {
		if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	if served := e.readyViewerModel(ctx, viewer); served == nil || len(served.rows) != 1 || e.BackgroundBusy() != 1 {
		t.Fatal("first read after upgrade did not queue a refresh alongside the saved rows")
	}
}

func TestPublicationInvalidatesAndReloadsOnAnotherNode(t *testing.T) {
	h := newHarness(t, nil)
	peer, err := New(h.e.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.Close)
	ctx := t.Context()
	const viewerID = 7
	for _, title := range []string{"Original", "Updated"} {
		prior := peer.RecommendationRevision(viewerID)
		revision, err := h.e.publishRecommendationModel(ctx, viewerID, samplePublication(viewerID, testNow, title), nil)
		if err != nil {
			t.Fatal(err)
		}
		if current := peer.RecommendationRevision(viewerID); current != revision || current <= prior {
			t.Fatalf("peer kept revision %d after publication %d (prior %d)", current, revision, prior)
		}
		model, err := peer.loadPublishedModel(ctx, viewerID)
		if err != nil || model == nil || model.version != revision || len(model.rows) != 1 {
			t.Fatalf("peer model did not reload: %+v, %v", model, err)
		}
		card := model.rows[0].items[0].t
		if card.Title != title || card.LibraryID != 19 || card.ThumbPath != "/wide.jpg" || card.EnforcementRating != "PG" ||
			card.KindPresentation == nil || card.KindPresentation.ViewerActions == nil ||
			card.KindPresentation.DetailFacts == nil || len(*card.KindPresentation.DetailFacts) != 1 || (*card.KindPresentation.DetailFacts)[0].Value != "First" {
			t.Fatalf("published title lost fields: %+v", card)
		}
	}
}

func TestDegradedEmptyModelKeepsGoodPublication(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	const viewerID = 7
	good := samplePublication(viewerID, testNow, "Last good")
	revision, err := h.e.publishRecommendationModel(ctx, viewerID, good, nil)
	if err != nil {
		t.Fatal(err)
	}
	failed := &userModel{degraded: true, taste: &Taste{UserID: viewerID}, rows: []*candRow{{id: "empty"}}}
	if _, err := h.e.publishRecommendationModel(ctx, viewerID, failed, good); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("degraded publication error = %v", err)
	}
	if current := h.e.RecommendationRevision(viewerID); current != revision {
		t.Fatalf("failed build changed revision %d to %d", revision, current)
	}
	got, err := h.e.loadPublishedModel(ctx, viewerID)
	if err != nil || got == nil || got.rows[0].items[0].t.Title != "Last good" {
		t.Fatalf("last good publication missing: %+v, %v", got, err)
	}
}

func TestCanceledRebuildStillPublishes(t *testing.T) {
	ready := make(chan struct{})
	h := newHarness(t, func(o *Options) { o.Ready = ready })
	viewer := &core.User{ID: 7}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := h.e.Rebuild(ctx, viewer); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request returned %v", err)
	}
	h.e.mu.Lock()
	flight := h.e.flights[viewer.ID]
	h.e.mu.Unlock()
	if flight == nil || flight == completedModelFlight {
		t.Fatal("rebuild did not leave a queued model")
	}

	close(ready)
	wait, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelWait()
	select {
	case <-flight.done:
		if flight.err != nil {
			t.Fatal(flight.err)
		}
	case <-wait.Done():
		t.Fatal(wait.Err())
	}
	if model, err := h.e.loadPublishedModel(wait, viewer.ID); err != nil || model == nil {
		t.Fatalf("detached build did not publish: %v", err)
	}
}

// A model published by a build with older row rules is stale however recent
// it is, so the first Home after an upgrade rebuilds it instead of serving
// its rows until ModelTTL. A newer build's model is left alone: two versions
// of a rolling upgrade must not rebuild each other's models in turn.
func TestModelPublishedUnderOlderRulesIsRebuilt(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rules int
		stale bool
	}{
		{"older build", modelRules - 1, true},
		{"this build", modelRules, false},
		{"newer build", modelRules + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			viewer := &core.User{ID: 7}
			published := samplePublication(viewer.ID, testNow, "Published")
			published.rules = tc.rules
			if _, err := h.e.publishRecommendationModel(ctx, viewer.ID, published, nil); err != nil {
				t.Fatal(err)
			}
			// The upgraded process starts with nothing in memory.
			upgraded, err := New(h.e.opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(upgraded.Close)
			served := upgraded.readyViewerModel(ctx, viewer)
			if served == nil || served.rules != tc.rules || len(served.rows) != 1 {
				t.Fatalf("first Home did not get the published model: %+v", served)
			}
			if !tc.stale {
				upgraded.mu.Lock()
				flight := upgraded.flights[viewer.ID]
				upgraded.mu.Unlock()
				if flight != nil {
					t.Fatal("a current model was queued for a rebuild")
				}
				return
			}
			// That request alone queued the rebuild; later ones get its result.
			for rebuilt := served; rebuilt == nil || rebuilt.version <= served.version || rebuilt.rules != modelRules; {
				select {
				case <-ctx.Done():
					t.Fatal("model was not rebuilt under the current rules")
				case <-time.After(10 * time.Millisecond):
				}
				rebuilt = upgraded.readyViewerModel(ctx, viewer)
			}
		})
	}
}

// coldPeer returns an engine that has none of the published models in
// memory, with every slot for reading one taken until release is called.
func coldPeer(t *testing.T, h *harness) (peer *Engine, release func()) {
	t.Helper()
	peer, err := New(h.e.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.Close)
	for range cap(peer.coldSlots) {
		peer.coldSlots <- struct{}{}
	}
	release = sync.OnceFunc(func() {
		for range cap(peer.coldSlots) {
			<-peer.coldSlots
		}
	})
	t.Cleanup(release)
	return peer, release
}

func (e *Engine) coldLoadOf(id int64) *coldLoad {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.coldLoads[id]
}

func TestFirstModelReadOutlivesItsRequest(t *testing.T) {
	h := newHarness(t, nil)
	const viewerID = 7
	if _, err := h.e.publishRecommendationModel(t.Context(), viewerID, samplePublication(viewerID, testNow, "Original"), nil); err != nil {
		t.Fatal(err)
	}
	peer, release := coldPeer(t, h)
	request, cancel := context.WithCancel(t.Context())
	cancel()
	if model, err := peer.loadModelForRequest(request, viewerID); model != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("an ended request got %+v, %v", model, err)
	}
	load := peer.coldLoadOf(viewerID)
	if load == nil {
		t.Fatal("the read ended with its request")
	}
	_, _ = peer.loadModelForRequest(request, viewerID)
	if peer.coldLoadOf(viewerID) != load {
		t.Fatal("a second request started a second read")
	}

	// Later requests share the read. One that joins it also sees a model
	// published after the read began.
	joined := make(chan *userModel, 2)
	for range cap(joined) {
		go func() {
			model, err := peer.loadModelForRequest(t.Context(), viewerID)
			if err != nil {
				t.Error(err)
			}
			joined <- model
		}()
	}
	revision, err := h.e.publishRecommendationModel(t.Context(), viewerID, samplePublication(viewerID, testNow, "Updated"), nil)
	if err != nil {
		t.Fatal(err)
	}
	release()
	for range cap(joined) {
		if model := <-joined; model == nil || model.version != revision || model.rows[0].items[0].t.Title != "Updated" {
			t.Fatalf("a request that joined the read got %+v, want revision %d", model, revision)
		}
	}
	if load.model == nil || peer.coldLoadOf(viewerID) != nil {
		t.Fatal("the read did not finish and leave")
	}
}

func TestModelBuildJoinsAFirstModelRead(t *testing.T) {
	h := newHarness(t, nil)
	peer, _ := coldPeer(t, h)
	read := errors.New("the read already running")
	load := &coldLoad{done: make(chan struct{}), err: read}
	close(load.done)
	peer.mu.Lock()
	peer.coldLoads[7] = load
	peer.mu.Unlock()
	if _, err := peer.buildAndStore(t.Context(), 7); !errors.Is(err, read) {
		t.Fatalf("the build read the model itself: %v", err)
	}
}

func TestPanicInAFirstModelReadEndsOnlyThatRead(t *testing.T) {
	h := newHarness(t, nil)
	peer, release := coldPeer(t, h)
	release()
	load := &coldLoad{done: make(chan struct{})}
	peer.runColdLoad(nil, 7, load) //nolint:staticcheck // the nil context panics
	if load.err == nil || load.model != nil {
		t.Fatalf("the read ended with %+v, %v", load.model, load.err)
	}
	<-load.done
}

func TestCloseEndsAFirstModelRead(t *testing.T) {
	h := newHarness(t, nil)
	peer, _ := coldPeer(t, h)
	request, cancel := context.WithCancel(t.Context())
	cancel()
	_, _ = peer.loadModelForRequest(request, 7)
	load := peer.coldLoadOf(7)
	if load == nil {
		t.Fatal("no read is waiting")
	}
	peer.Close()
	select {
	case <-load.done:
	default:
		t.Fatal("Close returned before the read ended")
	}
	if !errors.Is(load.err, context.Canceled) {
		t.Fatalf("the read ended with %v", load.err)
	}
}

// The models of the viewers seen last are in memory before they ask, the shared
// one after the first, and nothing more is read once a client is in the way.
func TestLoadModelsReadsOneAfterAnother(t *testing.T) {
	h := newHarness(t, nil)
	for _, id := range []int64{genericID, 7, 8, 9} {
		if _, err := h.e.publishRecommendationModel(t.Context(), id, samplePublication(id, testNow, "Stored"), nil); err != nil {
			t.Fatal(err)
		}
	}
	peer, release := coldPeer(t, h)
	release()
	running, begun := 0, 0
	stop := errors.New("a client waits")
	err := peer.LoadModels(t.Context(), []int64{7, 8, 9}, func(context.Context) (func(), error) {
		if running != 0 {
			t.Error("two at once")
		}
		if begun == 3 {
			return nil, stop
		}
		running, begun = running+1, begun+1
		return func() { running-- }, nil
	})
	if !errors.Is(err, stop) || running != 0 {
		t.Fatalf("ended with %v, %d running", err, running)
	}
	peer.mu.Lock()
	defer peer.mu.Unlock()
	if peer.models[7] == nil || peer.models[genericID] == nil || peer.models[8] == nil || peer.models[9] != nil {
		t.Fatalf("in memory: %v", peer.models)
	}
}

func TestModelReadAheadIsUsedOnceAndOnlyIfCurrent(t *testing.T) {
	h := newHarness(t, nil)
	const viewerID = 7
	publish := func(title string) uint64 {
		t.Helper()
		revision, err := h.e.publishRecommendationModel(t.Context(), viewerID, samplePublication(viewerID, testNow, title), nil)
		if err != nil {
			t.Fatal(err)
		}
		return revision
	}
	revision := publish("Original")
	for _, newer := range []bool{false, true} {
		peer, err := New(h.e.opts)
		if err != nil {
			t.Fatal(err)
		}
		peer.ReadAhead(viewerID)
		peer.mu.Lock()
		ahead := peer.ahead[viewerID]
		peer.mu.Unlock()
		<-ahead.done
		want := "Read ahead"
		ahead.output.Rows[0].Items[0].T.Title = want // tells it from the stored one
		if newer {
			want, revision = "Updated", publish("Updated")
		}
		model, err := peer.loadModelForRequest(t.Context(), viewerID)
		if err != nil || model == nil || model.version != revision || model.rows[0].items[0].t.Title != want {
			t.Fatalf("newer=%t: got %+v, %v, want %q at %d", newer, model, err, want, revision)
		}
		// The shared model was never published.
		if model, err := peer.loadModelForRequest(t.Context(), genericID); err != nil || model != nil {
			t.Fatalf("no shared model: %+v, %v", model, err)
		}
		peer.mu.Lock()
		left := len(peer.ahead)
		peer.mu.Unlock()
		if left != 0 {
			t.Fatalf("%d documents kept after their use", left)
		}
		peer.ReadAhead(viewerID)
		peer.Close() // ends the reading
	}
}

// Home serves saved titles, so a saved home video must keep its file name.
func TestPublishedTitleKeepsHomeVideo(t *testing.T) {
	for _, want := range []bool{true, false} {
		if got := decodeOutputTitle(encodeOutputTitle(core.Title{HomeVideo: want})).HomeVideo; got != want {
			t.Errorf("home video = %v, want %v", got, want)
		}
	}
}
