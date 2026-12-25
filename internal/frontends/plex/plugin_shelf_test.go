package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/go-chi/chi/v5"
)

type pluginShelfTestExperience struct {
	*kindVideoHubExperience
	read func(context.Context, *frontend.Viewer, frontend.Device, string, string) ([]frontend.Row, error)
}

type retainedPluginShelfTestExperience struct {
	*revisionedPluginShelfExperience
	retained func(context.Context, *frontend.Viewer, frontend.Device, string, string) (frontend.PluginShelfRows, error)
}

func (e *retainedPluginShelfTestExperience) PublishedViews(ctx context.Context) ([]frontend.View, error) {
	views, err := e.revisionedPluginShelfExperience.PublishedViews(ctx)
	// Pin-independent Home can read every visible library. This fixture
	// publishes only the native and plugin libraries its readers model.
	return slices.DeleteFunc(views, func(view frontend.View) bool {
		return view.ID != "1" && view.ID != "9"
	}), err
}

func (e *retainedPluginShelfTestExperience) PluginLibraryRetainedRows(ctx context.Context, v *frontend.Viewer, dev frontend.Device, view, tab string) (frontend.PluginShelfRows, error) {
	return e.retained(ctx, v, dev, view, tab)
}

func (e *pluginShelfTestExperience) PluginLibraryRows(ctx context.Context, v *frontend.Viewer, dev frontend.Device, view, tab string) (frontend.PluginShelfRows, error) {
	rows, err := e.read(ctx, v, dev, view, tab)
	return frontend.PluginShelfRows{Rows: rows, ScanTruncated: slices.ContainsFunc(rows, func(row frontend.Row) bool { return row.ScanTruncated })}, err
}

func TestHomeReusesThreeIndependentlySettledPluginShelves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads, builds atomic.Int32
		exp := &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
			kindVideoHubExperience: &kindVideoHubExperience{Experience: frontend.NoopExperience()},
			read: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, view, _ string) ([]frontend.Row, error) {
				reads.Add(1)
				timer := time.NewTimer(pluginShelfHomeWait + 50*time.Millisecond)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-timer.C:
					return []frontend.Row{{ID: "plugin:" + view + ":shelf:featured", Title: "Library " + view}}, nil
				}
			},
		}}
		srv := newTestServer(testServerDeps{Experience: exp})
		defer srv.Close()
		build := func(ctx context.Context, _ *http.Request) homeBuild {
			builds.Add(1)
			pr := FromContext(ctx)
			mc := hubContainer()
			mc.Hub = []model.Hub{{HubIdentifier: "movie.featured", Title: "Movies", Size: 1}}
			markHomePluginRead(ctx)
			for _, library := range []int{9, 10, 11} {
				shelf, _, err := srv.readPluginShelfRows(ctx, pr, Section{ID: library}, exp, nil)
				if err != nil {
					return homeBuild{err: err}
				}
				for _, row := range shelf.Rows {
					mc.Hub = append(mc.Hub, model.Hub{HubIdentifier: row.ID, Title: row.Title, Size: 1})
				}
			}
			mc.Size = len(mc.Hub)
			return homeBuild{mc: mc}
		}
		serve := func() *httptest.ResponseRecorder {
			ctx := withRequest(t.Context(), &Request{User: &ownerUser, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"})
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil)
			w := httptest.NewRecorder()
			srv.serveHome(w, req, "hubs/promoted", build)
			return w
		}
		epoch := frontend.HomeWorkEpoch()
		first := serve()
		if first.Code != http.StatusOK || first.Header().Get("X-Ether-Home-Partial") != "1" ||
			first.Header().Get("Cache-Control") != "no-store" || !strings.Contains(first.Body.String(), "Movies") ||
			strings.Contains(first.Body.String(), "Library 9") {
			t.Fatalf("Home while the shelves were running: %d %v %s", first.Code, first.Header(), first.Body.String())
		}
		time.Sleep(pluginShelfHomeWait + 100*time.Millisecond)
		synctest.Wait()
		if frontend.HomeWorkEpoch() != epoch {
			t.Fatal("Plex shelf completions invalidated unrelated Home work")
		}
		before := builds.Load()
		for range 2 {
			reopened := serve()
			body := reopened.Body.String()
			if reopened.Code != http.StatusOK || reopened.Header().Get("X-Ether-Home-Partial") != "" ||
				reopened.Header().Get("Cache-Control") == "no-store" ||
				!strings.Contains(body, "Library 9") || !strings.Contains(body, "Library 10") || !strings.Contains(body, "Library 11") {
				t.Fatalf("reopen did not serve the finished Home: %d %v %s", reopened.Code, reopened.Header(), body)
			}
		}
		if before != 2 || builds.Load() != before || reads.Load() != 3 {
			t.Fatalf("page builds before reopen %d, total builds %d, shelf reads %d; want 2/2/3", before, builds.Load(), reads.Load())
		}
	})
}

func TestLandedPluginShelvesSurviveUnrelatedHomeSettlement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		release := make(chan struct{})
		exp := &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
			kindVideoHubExperience: &kindVideoHubExperience{Experience: frontend.NoopExperience()},
			read: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, view, _ string) ([]frontend.Row, error) {
				reads.Add(1)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-release:
					return []frontend.Row{{ID: "library-" + view}}, nil
				}
			},
		}}
		srv := newTestServer(testServerDeps{Experience: exp})
		defer srv.Close()
		newHome := func() context.Context {
			ctx := context.WithValue(t.Context(), homePluginReadKey{}, &atomic.Bool{})
			ctx = context.WithValue(ctx, pluginHomeDeadlineKey{}, time.Now().Add(10*time.Millisecond))
			return reqmemo.With(ctx)
		}
		pr := &Request{User: &ownerUser, Product: "Plex for Apple TV", Platform: "tvOS"}
		ctx := newHome()
		for _, id := range []int{9, 10, 11} {
			rows, _, err := srv.readPluginShelfRows(ctx, pr, Section{ID: id}, exp, nil)
			if err != nil || len(rows.Rows) != 0 {
				t.Fatalf("slow shelf %d was not deferred: %v, %v", id, rows, err)
			}
		}
		frontend.HomeWorkSettled()
		close(release)
		synctest.Wait()
		frontend.HomeWorkSettled()
		ctx = newHome()
		for _, id := range []int{9, 10, 11} {
			rows, stale, err := srv.readPluginShelfRows(ctx, pr, Section{ID: id}, exp, nil)
			if err != nil || stale || len(rows.Rows) != 1 || rows.Rows[0].ID != fmt.Sprintf("library-%d", id) {
				t.Fatalf("landed shelf %d was lost after unrelated settlement: %v, %v, %v", id, rows, stale, err)
			}
		}
		if count := reads.Load(); count != 3 {
			t.Fatalf("shelf reads after unrelated settlement = %d, want 3", count)
		}
		exp.revision = "new library membership"
		_, _, err := srv.readPluginShelfRows(newHome(), pr, Section{ID: 9}, exp, nil)
		if err != nil || reads.Load() != 4 {
			t.Fatalf("changed membership must read the shelf again: %v, reads=%d", err, reads.Load())
		}
	})
}

func TestPluginShelfReadFailureIsRetryable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		movie := frontend.Title{Key: frontend.MovieKey(100), Type: frontend.TypeMovie, Title: "Healthy Movie", Year: 2025}
		base := testServerDeps{
			Catalog: &fakeCatalog{titles: map[frontend.RatingKey]frontend.Title{movie.Key: movie}},
			Recommender: &multiLibraryRecommender{

				bySection: map[int][]frontend.Hub{
					1: {{ID: "movie.featured", Title: "Healthy Movies", Type: frontend.TypeMovie, Items: []frontend.Title{movie}, Promoted: true}},
				},
			},
		}
		var readErr error
		var releaseRead <-chan struct{}
		exp := &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
			kindVideoHubExperience: &kindVideoHubExperience{Experience: base.experienceService()},
			read: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, _, _ string) ([]frontend.Row, error) {
				if releaseRead != nil {
					select {
					case <-releaseRead:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				if readErr != nil {
					return nil, fmt.Errorf("read plugin row: %w", readErr)
				}
				return []frontend.Row{{ID: "plugin:9:shelf:featured", Title: "Featured", Items: kindClipItems()}}, nil
			},
		}}
		srv := newTestServer(testServerDeps{Experience: exp})
		defer srv.Close()
		serveOnce := func(path string) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			ctx := withRequest(req.Context(), &Request{User: &ownerUser, Format: model.JSON})
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("section", "9")
			req = req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, rctx))
			switch req.URL.Path {
			case "/hubs/sections/9":
				srv.handleSectionHubs(rr, req)
			case "/hubs/items":
				srv.handleHubItems(rr, req)
			default:
				srv.handlePromotedHubs(rr, req)
			}
			return rr
		}
		// Hold the source past Home's short wait so both the partial
		// response and the eventual error are exercised.
		serve := func(path string) *httptest.ResponseRecorder {
			if strings.HasPrefix(path, "/hubs/items") {
				return serveOnce(path)
			}
			release := make(chan struct{})
			releaseRead = release
			rr := serveOnce(path)
			close(release)
			synctest.Wait()
			releaseRead = nil
			if rr.Code != http.StatusOK || rr.Header().Get("X-Ether-Home-Partial") == "" || rr.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%s before the read landed: status=%d headers=%v", path, rr.Code, rr.Header())
			}
			return serveOnce(path)
		}
		for _, tc := range []struct {
			err        error
			status     int
			retryAfter string
		}{
			{frontend.ErrNotAvailable, http.StatusServiceUnavailable, "1"},
			{frontend.ErrNotFound, http.StatusNotFound, ""},
			{frontend.ErrForbidden, http.StatusForbidden, ""},
			{frontend.ErrUnauthorized, http.StatusUnauthorized, ""},
		} {
			readErr = tc.err
			exp.revision = tc.err.Error()
			for _, path := range []string{"/hubs/sections/9", "/hubs/items?identifier=plugin:9:shelf:featured&contentDirectoryID=9", "/hubs/promoted?contentDirectoryID=9"} {
				rr := serve(path)
				if rr.Code != tc.status || rr.Header().Get("Retry-After") != tc.retryAfter {
					t.Errorf("%s, %v: status = %d, headers = %v", path, tc.err, rr.Code, rr.Header())
				}
			}
		}

		readErr = frontend.ErrNotAvailable
		exp.revision = "combined"
		const combined = "/hubs/promoted?contentDirectoryID=1,9"
		if rr := serve(combined); rr.Code != http.StatusOK || rr.Header().Get("Retry-After") != "" || !strings.Contains(rr.Body.String(), "Healthy Movie") {
			t.Fatalf("combined Home: status=%d headers=%v body=%s", rr.Code, rr.Header(), rr.Body.String())
		}
		readErr = nil
		exp.revision = "recovered"
		if rr := serve(combined); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Opening Cut") {
			t.Fatalf("combined Home after recovery: status=%d body=%s", rr.Code, rr.Body.String())
		}
	})
}

func TestPluginShelfReadsShareWorkAndCancelIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := newTestServer(testServerDeps{})
		defer srv.Close()
		var calls atomic.Int32
		release := make(chan struct{})
		exp := &pluginShelfTestExperience{read: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, _, _ string) ([]frontend.Row, error) {
			calls.Add(1)
			select {
			case <-release:
				return []frontend.Row{{ID: "featured"}}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}}
		first, cancel := context.WithCancel(t.Context())
		defer cancel()
		pr := &Request{User: &ownerUser, ClientID: "plexamp"}
		start := func(ctx context.Context, pr *Request) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, _, err := srv.readPluginShelfRows(ctx, pr, Section{ID: 9}, exp, nil)
				done <- err
			}()
			return done
		}
		firstDone := start(first, pr)
		synctest.Wait()
		secondDone := start(t.Context(), pr)
		otherClient := *pr
		otherClient.ClientID = "another-plexamp"
		otherDone := start(t.Context(), &otherClient)
		synctest.Wait()
		if got := calls.Load(); got != 2 {
			t.Errorf("row reads = %d, want one per client scope", got)
		}
		cancel()
		if err := <-firstDone; !errors.Is(err, context.Canceled) {
			t.Errorf("canceled caller: %v", err)
		}
		close(release)
		for _, done := range []<-chan error{secondDone, otherDone} {
			if err := <-done; err != nil {
				t.Errorf("remaining caller: %v", err)
			}
		}
	})
}

type revisionedPluginShelfExperience struct {
	*pluginShelfTestExperience
	revision string
}

func (e *revisionedPluginShelfExperience) HomeRevision(context.Context, *frontend.User) (frontend.HomeRevision, bool, error) {
	return frontend.HomeRevision{Viewer: e.revision}, true, nil
}

func TestPluginRecommendedWaitsForColdShelvesWithinResponseBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const rowID = "plugin:9:added"
		release := make(chan struct{})
		items := kindClipItems()
		// Both clips must pass the PG ceiling so the private clip's exclusion
		// depends on reading the restricted viewer's rows.
		for i := range items {
			items[i].ContentRating = "PG"
		}
		restricted := &frontend.User{ID: ownerUser.ID + 1, MaxContentRating: "PG", AllowedLibraries: []frontend.LibraryID{9}}
		slowViewer := *restricted
		slowViewer.ID++
		base := testServerDeps{Catalog: &fakeCatalog{}}
		base.Experience = &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
			kindVideoHubExperience: &kindVideoHubExperience{Experience: base.experienceService()},
			read: func(ctx context.Context, viewer *frontend.Viewer, _ frontend.Device, view, _ string) ([]frontend.Row, error) {
				if view != "9" || (viewer.ID != ownerUser.ID && viewer.ID != restricted.ID && viewer.ID != slowViewer.ID) {
					return nil, frontend.ErrForbidden
				}
				if viewer.ID == slowViewer.ID {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-release:
					}
				} else {
					time.Sleep(time.Millisecond)
				}
				visible := items
				if !viewer.IsOwner {
					visible = items[:1]
				}
				return []frontend.Row{{ID: rowID, Title: "Recently Added", Items: visible}}, nil
			},
		}}
		srv := newTestServer(base)
		defer srv.Close()
		start := func(viewer *frontend.User, budget time.Duration) <-chan *httptest.ResponseRecorder {
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				ctx, cancel := context.WithTimeout(t.Context(), budget)
				defer cancel()
				route := chi.NewRouteContext()
				route.URLParams.Add("section", "9")
				ctx = context.WithValue(ctx, chi.RouteCtxKey, route)
				ctx = withRequest(ctx, &Request{User: viewer, Format: model.JSON, Platform: "tvOS", Product: "Plex for Apple TV"})
				rr := httptest.NewRecorder()
				srv.handleSectionHubs(rr, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/sections/9?count=12", nil))
				done <- rr
			}()
			return done
		}
		denied := &frontend.User{ID: slowViewer.ID + 1, AllowedLibraries: []frontend.LibraryID{1}}
		if rr := <-start(denied, time.Second); rr.Code != http.StatusNotFound {
			t.Fatalf("viewer without a section grant: status=%d body=%s", rr.Code, rr.Body.String())
		}
		ownerFirst := start(&ownerUser, 15*time.Second)
		restrictedFirst := start(restricted, 15*time.Second)
		started := time.Now()
		slowFirst := start(&slowViewer, 15*time.Second)
		synctest.Wait()
		select {
		case rr := <-slowFirst:
			t.Fatalf("Recommended returned before the cold read or cutoff: status=%d body=%s", rr.Code, rr.Body.String())
		default:
		}
		if rr := <-slowFirst; rr.Code != http.StatusOK || rr.Header().Get("X-Ether-Home-Partial") != "1" || rr.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Recommended at cutoff: status=%d headers=%v body=%s", rr.Code, rr.Header(), rr.Body.String())
		}
		if waited := time.Since(started); waited != pluginShelfHomeWait {
			t.Errorf("a blocked plugin held Recommended for %s, want %s", waited, pluginShelfHomeWait)
		}
		close(release)
		assertComplete := func(rr *httptest.ResponseRecorder, wantPrivate bool) {
			t.Helper()
			body := rr.Body.String()
			if rr.Code != http.StatusOK || rr.Header().Get("X-Ether-Home-Partial") != "" ||
				!strings.Contains(body, rowID) || !strings.Contains(body, items[0].Title) || strings.Contains(body, items[1].Title) != wantPrivate {
				t.Fatalf("complete Recommended: status=%d headers=%v body=%s", rr.Code, rr.Header(), body)
			}
		}
		assertComplete(<-ownerFirst, true)
		assertComplete(<-restrictedFirst, false)
		synctest.Wait()
		assertComplete(<-start(&slowViewer, time.Second), false)
	})
}

func TestColdAppleTVHomeServesAuthorizedRetainedPluginShelves(t *testing.T) {
	const rowID = "plugin:9:shelf:featured"
	restricted := &frontend.User{ID: ownerUser.ID + 1, MaxContentRating: "PG", AllowedLibraries: []frontend.LibraryID{1, 9}}
	denied := &frontend.User{ID: ownerUser.ID + 2, AllowedLibraries: []frontend.LibraryID{1}}
	for _, tc := range []struct {
		name       string
		viewer     *frontend.User
		revoked    bool
		crossEpoch bool
	}{
		{name: "owner", viewer: &ownerUser},
		{name: "restricted", viewer: restricted},
		{name: "forbidden library", viewer: denied},
		{name: "revoked saved rows", viewer: restricted, revoked: true},
		{name: "read started before settlement", viewer: &ownerUser, crossEpoch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				movie := frontend.Title{Key: frontend.MovieKey(100), Type: frontend.TypeMovie, Title: "Healthy Movie", ContentRating: "PG", Year: 2025}
				items := kindClipItems()
				for i := range items {
					items[i].ContentRating = "PG"
				}
				base := testServerDeps{
					Catalog: &fakeCatalog{titles: map[frontend.RatingKey]frontend.Title{movie.Key: movie}},
					Recommender: presentLayout{
						fakeRecommender: &fakeRecommender{section: map[frontend.MediaType][]frontend.Hub{
							frontend.TypeMovie: {{ID: "movie.featured", Title: "Featured Movies", Type: frontend.TypeMovie, Items: []frontend.Title{movie}, Promoted: true}},
						}},
						stamp: "retained-home",
						order: []string{"movie.featured", rowID},
						present: map[string]frontend.RowPresentation{
							rowID: {Library: 9, ExplicitLibrary: true},
						},
					},
				}
				release := make(chan struct{})
				var savedReads, ordinaryReads atomic.Int32
				var ready atomic.Bool
				rows := func(v *frontend.Viewer, fresh bool) []frontend.Row {
					visible := slices.Clone(items)
					if !v.IsOwner {
						visible = visible[:1]
					}
					if fresh {
						visible[0].Title = "Newly Indexed Clip"
					}
					return []frontend.Row{{ID: rowID, Title: "Featured", Items: visible}}
				}
				exp := &retainedPluginShelfTestExperience{
					revisionedPluginShelfExperience: &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
						kindVideoHubExperience: &kindVideoHubExperience{Experience: base.experienceService()},
						read: func(ctx context.Context, v *frontend.Viewer, _ frontend.Device, view, tab string) ([]frontend.Row, error) {
							if v.ID != tc.viewer.ID || view != "9" || tab != "" {
								t.Errorf("ordinary read used viewer %d, library %q, tab %q", v.ID, view, tab)
								return nil, frontend.ErrForbidden
							}
							attempt := ordinaryReads.Add(1)
							if tc.crossEpoch && attempt > 1 {
								return rows(v, true), nil
							}
							select {
							case <-release:
								if tc.crossEpoch {
									frontend.ReportHomeWorkPending(ctx)
									return rows(v, false), nil
								}
								return rows(v, true), nil
							case <-ctx.Done():
								return nil, ctx.Err()
							}
						},
					}},
					retained: func(ctx context.Context, v *frontend.Viewer, _ frontend.Device, view, tab string) (frontend.PluginShelfRows, error) {
						if v.ID != tc.viewer.ID || view != "9" || tab != "" {
							return frontend.PluginShelfRows{}, frontend.ErrForbidden
						}
						savedReads.Add(1)
						if ready.Load() {
							return frontend.PluginShelfRows{}, nil
						}
						if tc.revoked {
							responseexpiry.From(ctx).Depend(responseexpiry.Checks{func(context.Context) bool { return false }})
						}
						return frontend.PluginShelfRows{Rows: rows(v, false), Retained: true, Pending: true}, nil
					},
				}
				base.Experience = exp
				srv := newTestServer(base)
				defer srv.Close()
				serve := func() *httptest.ResponseRecorder {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					ctx = withRequest(ctx, &Request{User: tc.viewer, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS", Device: "Apple TV"})
					const path = "/hubs?contentDirectoryID=1,9&pinnedContentDirectoryID=1,9&count=12&includeMeta=1&excludeFields=summary"
					rr := httptest.NewRecorder()
					srv.handleHubs(rr, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
					return rr
				}
				start := time.Now()
				first := serve()
				// The saved rows are on it, so nobody waits for a read that may be stuck.
				if took := time.Since(start); took > pluginShelfHomeWait {
					t.Errorf("first Home after %s", took)
				}
				visible := tc.viewer != denied && !tc.revoked
				body := first.Body.String()
				if first.Code != http.StatusOK || !strings.Contains(body, movie.Title) || strings.Contains(body, items[0].Title) != visible ||
					strings.Contains(body, items[1].Title) != (visible && tc.viewer.IsOwner) {
					t.Fatalf("first Home: status=%d headers=%v body=%s", first.Code, first.Header(), body)
				}
				if tc.viewer != denied && (first.Header().Get("X-Ether-Home-Partial") != "1" || first.Header().Get("Cache-Control") != "no-store") {
					t.Fatalf("an incomplete Home lost its refresh markers: %v", first.Header())
				}
				synctest.Wait()
				wantReads := int32(1)
				if tc.viewer == denied {
					wantReads = 0
				}
				srv.pluginShelfLastGood.mu.Lock()
				completeSnapshots := len(srv.pluginShelfLastGood.entries)
				srv.pluginShelfLastGood.mu.Unlock()
				if savedReads.Load() != wantReads || ordinaryReads.Load() != wantReads || completeSnapshots != 0 {
					t.Fatalf("saved reads=%d ordinary reads=%d complete snapshots=%d", savedReads.Load(), ordinaryReads.Load(), completeSnapshots)
				}
				assertCurrent := func(current *httptest.ResponseRecorder) {
					t.Helper()
					if current.Code != http.StatusOK || current.Header().Get("X-Ether-Home-Partial") != "" ||
						!strings.Contains(current.Body.String(), "Newly Indexed Clip") || strings.Contains(current.Body.String(), items[0].Title) {
						t.Fatalf("Home after settlement: status=%d headers=%v body=%s", current.Code, current.Header(), current.Body.String())
					}
				}
				if tc.crossEpoch {
					ready.Store(true)
					frontend.HomeWorkSettled()
					assertCurrent(serve())
					if got := ordinaryReads.Load(); got != 2 {
						t.Fatalf("ordinary reads across settlement = %d, want one per epoch", got)
					}
				}
				close(release)
				synctest.Wait()
				if tc.viewer != denied {
					assertCurrent(serve())
				}
			})
		})
	}
}

func TestColdHomeRetainedPluginLookupSharesOneBoundedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := testServerDeps{Catalog: &fakeCatalog{}}
		var reads int
		exp := &retainedPluginShelfTestExperience{
			revisionedPluginShelfExperience: &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
				kindVideoHubExperience: &kindVideoHubExperience{Experience: base.experienceService()},
				read: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, _, _ string) ([]frontend.Row, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
			}},
			retained: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, _, _ string) (frontend.PluginShelfRows, error) {
				reads++
				<-ctx.Done()
				return frontend.PluginShelfRows{}, ctx.Err()
			},
		}
		base.Experience = exp
		srv := newTestServer(base)
		defer srv.Close()
		ctx := reqmemo.With(context.WithValue(t.Context(), homePluginReadKey{}, &atomic.Bool{}))
		pr := &Request{User: &ownerUser, Product: "Plex for Apple TV", Platform: "tvOS"}
		started := time.Now()
		for _, id := range []int{9, 10} {
			got, _, err := srv.readPluginShelfRows(ctx, pr, Section{ID: id}, exp, nil)
			if err != nil || len(got.Rows) != 0 {
				t.Fatalf("expired retained read returned %v, %v", got, err)
			}
		}
		if elapsed := time.Since(started); reads != 1 || elapsed != pluginShelfHomeWait {
			t.Fatalf("cold Home spent %v in %d retained reads", elapsed, reads)
		}
	})
}

func TestColdHomeOrdinaryPluginReadsShareOneDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := testServerDeps{Catalog: &fakeCatalog{}}
		exp := &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
			kindVideoHubExperience: &kindVideoHubExperience{Experience: base.experienceService()},
			read: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, _, _ string) ([]frontend.Row, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}}
		base.Experience = exp
		srv := newTestServer(base)
		defer srv.Close()
		ctx := reqmemo.WithPageSnapshot(context.WithValue(t.Context(), homePluginReadKey{}, &atomic.Bool{}))
		pr := &Request{User: &ownerUser}
		started := time.Now()
		for _, id := range []int{9, 10} {
			got, _, err := srv.readPluginShelfRows(ctx, pr, Section{ID: id}, exp, nil)
			if err != nil || len(got.Rows) != 0 {
				t.Fatalf("blocked shelf %d returned %v, %v", id, got, err)
			}
		}
		if elapsed := time.Since(started); elapsed != pluginShelfHomeWait {
			t.Fatalf("two blocked shelves held Home for %s, want %s", elapsed, pluginShelfHomeWait)
		}
	})
}

func TestIncompletePluginShelfServesRowsWithoutPublishingCaches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const rowID = "plugin:9:shelf:featured"
		base := testServerDeps{Catalog: &fakeCatalog{}}
		partial := true
		var readErr error
		exp := &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
			kindVideoHubExperience: &kindVideoHubExperience{Experience: base.experienceService()},
			read: func(context.Context, *frontend.Viewer, frontend.Device, string, string) ([]frontend.Row, error) {
				if readErr != nil {
					return nil, readErr
				}
				items := kindClipItems()
				if partial {
					items[0].Title = "Partial Cut"
					items = items[:1]
				}
				return []frontend.Row{{ID: rowID, Title: "Featured", Items: items, ScanTruncated: partial}}, nil
			},
		}}
		base.Experience = exp
		srv := newTestServer(base)
		defer srv.Close()
		pr := &Request{User: &ownerUser, Format: model.JSON}
		section := func(path string) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			route := chi.NewRouteContext()
			route.URLParams.Add("section", "9")
			ctx := withRequest(context.WithValue(req.Context(), chi.RouteCtxKey, route), pr)
			if req.URL.Path == "/hubs/sections/9" {
				srv.handleSectionHubs(rr, req.WithContext(ctx))
			} else {
				srv.handlePromotedHubs(rr, req.WithContext(ctx))
			}
			return rr
		}
		items := func() *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/hubs/items?identifier="+rowID+"&contentDirectoryID=9", nil)
			srv.handleHubItems(rr, req.WithContext(withRequest(req.Context(), pr)))
			return rr
		}
		paths := []string{"/hubs/sections/9", "/hubs/promoted?contentDirectoryID=1,9"}
		for _, path := range paths {
			// Home never waits on the read; the rebuild after it lands
			// serves its rows.
			_ = section(path)
			synctest.Wait()
			if rr := section(path); rr.Code != http.StatusOK || rr.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rr.Body.String(), "Partial Cut") {
				t.Fatalf("partial %s: status=%d headers=%v body=%s", path, rr.Code, rr.Header(), rr.Body.String())
			}
		}
		if rr := items(); rr.Code != http.StatusOK || rr.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rr.Body.String(), "Partial Cut") {
			t.Fatalf("partial continuation: status=%d headers=%v body=%s", rr.Code, rr.Header(), rr.Body.String())
		}
		srv.emittedHubMu.Lock()
		remembered := len(srv.emittedHubs)
		srv.emittedHubMu.Unlock()
		srv.shelfMu.Lock()
		cuts, generations := len(srv.shelfCuts), len(srv.shelfGenerations)
		srv.shelfMu.Unlock()
		if remembered != 0 || cuts != 0 || generations != 0 {
			t.Fatalf("partial shelf published %d hubs, %d cuts, %d generations", remembered, cuts, generations)
		}

		readErr = frontend.ErrNotAvailable
		if rr := items(); rr.Code != http.StatusServiceUnavailable || rr.Header().Get("Retry-After") == "" {
			t.Fatalf("empty timeout with no complete snapshot: status=%d headers=%v", rr.Code, rr.Header())
		}
		partial, readErr = false, nil
		exp.revision = "recovered"
		for _, path := range paths {
			_ = section(path)
			synctest.Wait()
			if rr := section(path); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Opening Cut") {
				t.Fatalf("recovered %s: status=%d body=%s", path, rr.Code, rr.Body.String())
			}
		}
		// A shelf the complete rows hold is answered from them at once; the
		// read refreshes behind the answer and a partial or failed read
		// leaves them in place.
		partial = true
		for _, step := range []string{"partial refresh", "failed refresh"} {
			if step == "failed refresh" {
				readErr = frontend.ErrNotAvailable
			}
			result, stale, err := srv.readPluginShelfRows(t.Context(), pr, Section{ID: 9}, exp, []string{rowID})
			if err != nil || !stale || len(result.Rows) != 1 || result.Rows[0].Items[0].Title != "Opening Cut" {
				t.Fatalf("%s behind a complete snapshot: rows=%d stale=%v err=%v", step, len(result.Rows), stale, err)
			}
			synctest.Wait()
		}
	})
}

func TestDesignerPluginShelfCutsTrackOrderedMembership(t *testing.T) {
	const rowID = "movie.rarchive"
	const scopedID = rowID + "@1"
	base := testServerDeps{Catalog: &fakeCatalog{}}
	base.Experience = &kindVideoHubExperience{Experience: base.experienceService()}
	srv := newTestServer(base)
	defer srv.Close()
	pr := &Request{User: &ownerUser, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"}
	section := Section{ID: 1, Type: frontend.TypeMovie}
	old := kindClipItems()
	added := old[0]
	added.Key = frontend.PluginKey(903)
	added.Title = "Newly Indexed Clip"
	key := hubItemsKey(frontend.Hub{ID: scopedID}, hubCtx{section: section.ID})
	paint := func(items []frontend.Title, partial bool) model.Hub {
		ctx, expiry := responseexpiry.Track(withRequest(t.Context(), pr), nil)
		if partial {
			expiry.MarkPartial()
		}
		h := frontend.Hub{ID: rowID, Title: "Archive selection", Type: frontend.TypeMovie, Context: "hub.movie.shelf",
			Items: items[:1], PublishedItems: items}
		row := srv.prepareHomeHub(ctx, pr, hubSpec{Hub: h, key: key, membershipChecked: true},
			hubCtx{renderSec: &section, visible: 1}, srv.sectionVisibility(ctx, section))
		return row.paint(ctx)
	}
	token := func(row model.Hub) string {
		t.Helper()
		link, err := url.Parse(row.Key)
		if err != nil {
			t.Fatal(err)
		}
		return link.Query().Get(shelfGenerationParam)
	}
	if row := paint(old, true); row.Size != 1 || row.Metadata[0].RatingKey != old[0].Key.String() || token(row) != "" || row.ShelfGeneration != "" {
		t.Fatalf("retained preview published a continuation or lost its authorized row: %+v", row)
	}
	srv.shelfMu.Lock()
	cuts, generations := len(srv.shelfCuts), len(srv.shelfGenerations)
	srv.shelfMu.Unlock()
	if cuts != 0 || generations != 0 {
		t.Fatalf("retained preview stored %d cuts and %d generations", cuts, generations)
	}
	first := token(paint(old, false))
	newOrder := []frontend.Title{added, old[0], old[1]}
	fresh := paint(newOrder, false)
	second := token(fresh)
	if first == "" || second == "" || first == second || fresh.Size != 1 || fresh.Metadata[0].RatingKey != added.Key.String() {
		t.Fatalf("fresh ordered membership reused the previous cut: first=%q second=%q row=%+v", first, second, fresh)
	}
	reordered := []frontend.Title{added, old[1], old[0]}
	third := token(paint(reordered, false))
	if third == "" || second == third {
		t.Fatal("reordering cards beyond the preview did not publish a new cut")
	}
	for _, expected := range []struct {
		token string
		items []frontend.Title
	}{{first, old}, {second, newOrder}, {third, reordered}} {
		got, ok, err := srv.readPublishedHub(t.Context(), pr, scopedID, expected.token, "", []int{section.ID}, false)
		if err != nil || !ok || !slices.EqualFunc(got.Items, expected.items, func(a, b frontend.Title) bool { return a.Key == b.Key }) {
			t.Fatalf("issued cut %q changed: rows=%v ok=%t err=%v", expected.token, got.Items, ok, err)
		}
	}
	other := *pr
	other.User = &frontend.User{ID: ownerUser.ID + 1, AllowedLibraries: []frontend.LibraryID{1, 9}}
	if _, ok, err := srv.readPublishedHub(t.Context(), &other, scopedID, first, "", []int{section.ID}, false); ok || !errors.Is(err, frontend.ErrNotFound) {
		t.Fatalf("older cut escaped its viewer scope: ok=%t err=%v", ok, err)
	}
}

func TestPluginShelfReadsDoNotRejectAColdLibraryAtCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const rowID = "plugin:14:shelf:featured"
		exp := &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
			kindVideoHubExperience: &kindVideoHubExperience{Experience: frontend.NoopExperience()},
			read: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, view, _ string) ([]frontend.Row, error) {
				if view == "14" {
					return []frontend.Row{{ID: rowID, Items: kindClipItems()}}, nil
				}
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}}
		srv := newTestServer(testServerDeps{Experience: exp})
		defer srv.Close()
		pr := &Request{User: &ownerUser, ClientID: "plexamp"}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for id := 10; id < 14; id++ {
			go func() {
				_, _, _ = srv.readPluginShelfRows(ctx, pr, Section{ID: id}, exp, nil)
			}()
		}
		synctest.Wait()
		rows, stale, err := srv.readPluginShelfRows(ctx, pr, Section{ID: 14}, exp, nil)
		if err != nil || stale || len(rows.Rows) != 1 || rows.Rows[0].ID != rowID {
			t.Fatalf("cold shelf with other reads in flight: rows=%d stale=%v err=%v", len(rows.Rows), stale, err)
		}
	})
}

func TestPluginShelfSharesAcrossDevicesAndCancelsWithoutWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var starts atomic.Int32
		stopped := make(chan struct{}, 2)
		exp := &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
			kindVideoHubExperience: &kindVideoHubExperience{Experience: frontend.NoopExperience()},
			read: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, _, _ string) ([]frontend.Row, error) {
				starts.Add(1)
				<-ctx.Done()
				stopped <- struct{}{}
				return nil, ctx.Err()
			},
		}}
		srv := newTestServer(testServerDeps{Experience: exp})
		defer srv.Close()
		start := func(id, language string) (context.CancelFunc, <-chan error) {
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				pr := &Request{User: &ownerUser, ClientID: id, Language: language}
				_, _, err := srv.readPluginShelfRows(ctx, pr, Section{ID: 9}, exp, nil)
				done <- err
			}()
			synctest.Wait()
			return cancel, done
		}
		cancelFirst, first := start("one", "en-US")
		defer cancelFirst()
		cancelSecond, second := start("two", "en-CA")
		defer cancelSecond()
		if calls := starts.Load(); calls != 1 {
			t.Fatalf("started %d reads for the same shelf", calls)
		}
		cancelFirst()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatalf("first waiter: %v", err)
		}
		synctest.Wait()
		select {
		case <-stopped:
			t.Fatal("read canceled with a waiter remaining")
		default:
		}
		cancelSecond()
		if err := <-second; !errors.Is(err, context.Canceled) {
			t.Fatalf("last waiter: %v", err)
		}
		synctest.Wait()
		select {
		case <-stopped:
		default:
			t.Fatal("read still running without waiters")
		}
		cancelNext, next := start("three", "en")
		defer cancelNext()
		if calls := starts.Load(); calls != 2 {
			t.Fatalf("replacement joined the canceled read: %d starts", calls)
		}
		cancelNext()
		<-next
	})
}

func TestPluginShelfUsesRecentRowsDuringSlowRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exp := &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
			kindVideoHubExperience: &kindVideoHubExperience{Experience: frontend.NoopExperience()},
		}, revision: "initial"}
		srv := newTestServer(testServerDeps{Experience: exp})
		defer srv.Close()
		var slow atomic.Bool
		var recovered atomic.Bool
		exp.read = func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, _, _ string) ([]frontend.Row, error) {
			if slow.Load() {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			items := kindClipItems()
			if recovered.Load() {
				items[0].Title = "Fresh Cut"
			}
			sibling := kindClipItems()
			sibling[0].Title = "Sibling Cut"
			return []frontend.Row{
				{ID: "plugin:9:shelf:featured", Title: "Featured", Items: items},
				{ID: "plugin:9:shelf:sibling", Title: "Sibling", Items: sibling},
			}, nil
		}
		pr := &Request{User: &ownerUser, ClientID: "plexamp", Format: model.JSON}
		sec := Section{ID: 9}
		candidates := []string{"plugin:9:shelf:featured"}
		if rows, stale, err := srv.readPluginShelfRows(t.Context(), pr, sec, exp, nil); len(rows.Rows) != 2 || stale || err != nil {
			t.Fatalf("prime snapshot: rows=%d stale=%v err=%v", len(rows.Rows), stale, err)
		}
		slow.Store(true)
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/hubs/items?identifier=plugin:9:shelf:featured&contentDirectoryID=9", nil)
		srv.handleHubItems(rr, req.WithContext(withRequest(t.Context(), pr)))
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Opening Cut") {
			t.Fatalf("slow shelf: status=%d body=%s", rr.Code, rr.Body.String())
		}
		srv.emittedHubMu.Lock()
		remembered := len(srv.emittedHubs)
		srv.emittedHubMu.Unlock()
		if remembered != 0 {
			t.Fatalf("stale response renewed %d advertised shelves", remembered)
		}

		srv.shelfMu.Lock()
		cuts, generations := len(srv.shelfCuts), len(srv.shelfGenerations)
		srv.shelfMu.Unlock()
		if cuts != 0 || generations != 0 {
			t.Fatalf("stale response stored %d cuts and %d generations", cuts, generations)
		}

		exp.revision = "changed"
		if rows, stale, err := srv.readPluginShelfRows(t.Context(), pr, sec, exp, candidates); len(rows.Rows) != 0 || stale || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("changed revision: rows=%d stale=%v err=%v", len(rows.Rows), stale, err)
		}
		exp.revision = "initial"
		time.Sleep(pluginShelfLastGoodTTL)
		if rows, stale, err := srv.readPluginShelfRows(t.Context(), pr, sec, exp, candidates); len(rows.Rows) != 0 || stale || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired snapshot: rows=%d stale=%v err=%v", len(rows.Rows), stale, err)
		}
		recovered.Store(true)
		slow.Store(false)
		rr = httptest.NewRecorder()
		srv.handleHubItems(rr, req.WithContext(withRequest(t.Context(), pr)))
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Fresh Cut") || strings.Contains(rr.Body.String(), "Sibling Cut") {
			t.Fatalf("recovered shelf: status=%d body=%s", rr.Code, rr.Body.String())
		}
		srv.emittedHubMu.Lock()
		remembered = len(srv.emittedHubs)
		srv.emittedHubMu.Unlock()
		if remembered != 1 {
			t.Fatalf("continuation remembered %d shelves, want only the requested one", remembered)
		}

		req = httptest.NewRequest(http.MethodGet, "/hubs/items?identifier=plugin:9:shelf:featured@9", nil)
		rr = httptest.NewRecorder()
		srv.handleHubItems(rr, req.WithContext(withRequest(t.Context(), pr)))
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Fresh Cut") {
			t.Fatalf("suffixed continuation without section scope: status=%d body=%s", rr.Code, rr.Body.String())
		}
		restricted := *pr.User
		restricted.IsOwner = false
		restricted.AllowedLibraries = []frontend.LibraryID{1}
		restrictedRequest := *pr
		restrictedRequest.User = &restricted
		rr = httptest.NewRecorder()
		srv.handleHubItems(rr, req.WithContext(withRequest(t.Context(), &restrictedRequest)))
		if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "Fresh Cut") {
			t.Fatalf("disallowed continuation: status=%d body=%s", rr.Code, rr.Body.String())
		}
	})
}

// A cold start has no published plugin rows and its first read can be slow.
// Home answers with its other rows within the shelf budget and is rebuilt
// with the plugin rows once the read lands.
func TestColdPluginShelfReadDoesNotHoldHome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		movie := frontend.Title{Key: frontend.MovieKey(100), Type: frontend.TypeMovie, Title: "Healthy Movie", Year: 2025}
		base := testServerDeps{
			Catalog: &fakeCatalog{titles: map[frontend.RatingKey]frontend.Title{movie.Key: movie}},
			Recommender: &multiLibraryRecommender{
				bySection: map[int][]frontend.Hub{
					1: {{ID: "movie.featured", Title: "Healthy Movies", Type: frontend.TypeMovie, Items: []frontend.Title{movie}, Promoted: true}},
				},
			},
		}
		release := make(chan struct{})
		var reads atomic.Int32
		exp := &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
			kindVideoHubExperience: &kindVideoHubExperience{Experience: base.experienceService()},
			read: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, _, _ string) ([]frontend.Row, error) {
				reads.Add(1)
				select {
				case <-release:
					return []frontend.Row{{ID: "plugin:9:shelf:featured", Title: "Featured", Items: kindClipItems()}}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
		}}
		srv := newTestServer(testServerDeps{Experience: exp})
		defer srv.Close()
		fresh := frontend.PageFreshness{Config: 1, Layout: 1, KindSync: 1}
		srv.mutateHost(func(host *frontend.Host) {
			host.PageFreshness = func() frontend.PageFreshness { return fresh }
		})
		serve := func(path string) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			srv.handlePromotedHubs(rr, req.WithContext(withRequest(req.Context(), &Request{User: &ownerUser, Format: model.JSON})))
			return rr
		}
		paths := []string{"/hubs/promoted?contentDirectoryID=1,9", "/hubs/promoted?contentDirectoryID=9"}
		for _, path := range paths {
			start := time.Now()
			rr := serve(path)
			if waited := time.Since(start); rr.Code != http.StatusOK || waited > pluginShelfHomeWait ||
				rr.Header().Get("X-Ether-Home-Partial") != "1" || rr.Header().Get("Cache-Control") != "no-store" ||
				strings.Contains(rr.Body.String(), "Opening Cut") {
				t.Fatalf("%s during a cold plugin read: status=%d waited=%v body=%s", path, rr.Code, waited, rr.Body.String())
			}
		}
		if rr := serve(paths[0]); !strings.Contains(rr.Body.String(), "Healthy Movie") {
			t.Fatalf("Home without plugin rows: %s", rr.Body.String())
		}
		// The shared read runs on its own goroutine, which Home does not
		// wait for; let it reach its pending state before counting.
		synctest.Wait()
		if n := reads.Load(); n != 1 {
			t.Errorf("plugin rows read %d times while pending, want the one shared read", n)
		}
		idle := srv.pluginShelfWork.Idle()
		if idle == nil || !slices.Contains(srv.backgroundSignals(), idle) {
			t.Fatal("pending plugin shelf missing from background work")
		}
		close(release)
		synctest.Wait()
		select {
		case <-idle:
		default:
			t.Fatal("plugin shelf work still pending after publication")
		}
		for _, path := range paths {
			if rr := serve(path); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Opening Cut") {
				t.Fatalf("%s after the read finished: status=%d body=%s", path, rr.Code, rr.Body.String())
			}
		}
		// Published rows serve the owner's library visit complete. Its read
		// still runs for the library's open hook, without holding the page.
		library := func() *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/hubs/sections/9", nil)
			route := chi.NewRouteContext()
			route.URLParams.Add("section", "9")
			ctx := withRequest(context.WithValue(req.Context(), chi.RouteCtxKey, route), &Request{User: &ownerUser, Format: model.JSON})
			srv.handleSectionHubs(rr, req.WithContext(ctx))
			return rr
		}
		release = make(chan struct{})
		for range 2 {
			start := time.Now()
			rr := library()
			if waited := time.Since(start); rr.Code != http.StatusOK || waited != 0 || rr.Header().Get("X-Ether-Home-Partial") != "" || !strings.Contains(rr.Body.String(), "Opening Cut") {
				t.Fatalf("owner's library visit with published rows: status=%d waited=%v headers=%v body=%s", rr.Code, waited, rr.Header(), rr.Body.String())
			}
		}
		close(release)
		synctest.Wait()
	})
}
