package mediabrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// homeFolderServer has Home rows whose builds a test can hold and change.
type homeFolderServer struct {
	frontendtest.Experience
	t        *testing.T
	inst     frontend.Instance
	policy   atomic.Int64
	revision atomic.Uint64

	mu      sync.Mutex
	rows    []frontend.Row
	pending bool
	gate    chan struct{}
}

func (s *homeFolderServer) PolicyGeneration(context.Context) (int64, error) {
	return s.policy.Load(), nil
}

func homeFolderRow(id, title string) frontend.Row {
	return frontend.Row{ID: id, Title: title, Purpose: frontend.RowRecommendation, Items: []frontend.Title{
		{Key: core.MovieKey(4), Type: core.TypeMovie, Title: "In " + title},
	}}
}

func newHomeFolderServer(t *testing.T, surface frontend.Frontend, saved frontend.Host, as ...func(*homeFolderServer) frontend.Experience) *homeFolderServer {
	t.Helper()
	s := &homeFolderServer{t: t, rows: []frontend.Row{homeFolderRow("home.films", "Trending Films"), homeFolderRow("home.series", "Trending Series")}}
	s.ViewsFunc = func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
		return []frontend.View{{ID: "1", Name: "Movies", Type: core.TypeMovie}}, nil
	}
	s.UserDataFunc = func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
		return nil, nil
	}
	s.RowsFunc = func(ctx context.Context, _ frontend.RowRequest) ([]frontend.Row, error) {
		s.mu.Lock()
		gate := s.gate
		s.mu.Unlock()
		if gate != nil {
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pending {
			frontend.ReportHomeWorkPending(ctx)
		}
		return append([]frontend.Row(nil), s.rows...), nil
	}
	host := saved
	host.Experience = s
	for _, wrap := range as {
		host.Experience = wrap(s)
	}
	host.Sessions = frontendtest.Sessions{}
	host.RecommendationRevision = func(int64) uint64 { return s.revision.Load() }
	host.Identity = frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
		if token == "bob" {
			return &frontend.Viewer{ID: 2, Username: "bob"}, nil
		}
		if token == "ada-limited" {
			return &frontend.Viewer{ID: 1, Username: "ada", AllowedLibraries: []core.LibraryID{1}}, nil
		}
		return &frontend.Viewer{ID: 1, Username: "ada", IsOwner: true}, nil
	}}
	inst, err := surface.Mount(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	s.inst = inst
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	return s
}

// hold makes the next Home build wait until the returned func is called.
func (s *homeFolderServer) hold() func() {
	gate := make(chan struct{})
	s.mu.Lock()
	s.gate = gate
	s.mu.Unlock()
	release := sync.OnceFunc(func() { close(gate) })
	s.t.Cleanup(release)
	return release
}

func (s *homeFolderServer) setRows(pending bool, rows ...frontend.Row) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows, s.pending = rows, pending
}

func (s *homeFolderServer) getCtx(ctx context.Context, token, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	r.Header.Set("X-Emby-Token", token)
	r.Header.Set("X-Emby-Device-Id", "tv")
	r.Header.Set("X-Emby-Client", "Infuse-Direct")
	w := httptest.NewRecorder()
	s.inst.Handler().ServeHTTP(w, r)
	return w
}

func (s *homeFolderServer) get(token, path string) *httptest.ResponseRecorder {
	return s.getCtx(s.t.Context(), token, path)
}

func (s *homeFolderServer) want(path, text string) {
	s.t.Helper()
	if w := s.get("ada", path); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), text) {
		s.t.Errorf("%s = %d %s, want %q", path, w.Code, w.Body, text)
	}
}

func homeFolderID(t *testing.T, viewer int64, row string) string {
	t.Helper()
	id, err := ids.GUID(ids.View, personalViewNumber(viewer, row))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestKnownHomeFolderAnswersDuringRebuild(t *testing.T) {
	for _, surface := range []frontend.Frontend{Jellyfin{MachineID: "test"}, Emby{MachineID: "test"}} {
		t.Run(string(surface.Describe().ID), func(t *testing.T) {
			s := newHomeFolderServer(t, surface, frontend.Host{})
			films, series := homeFolderID(t, 1, "home.films"), homeFolderID(t, 1, "home.series")
			s.want("/UserViews?userId="+homeFolderUser(t), films)

			release := s.hold()
			s.revision.Add(1)
			// The build is held until release, so these answers cannot be its.
			s.want("/Items/"+films, "Trending Films")
			s.want("/Items/"+series, "Trending Series")
			s.want("/Items?ParentId="+films, "In Trending Films")
			s.want("/Items/Latest?ParentId="+films, "In Trending Films")
			if w := s.get("bob", "/Users/"+homeFolderUser(t)+"/Items/"+films); w.Code == http.StatusOK {
				t.Errorf("another viewer read the folder: %s", w.Body)
			}

			s.setRows(false, homeFolderRow("home.series", "Trending Series"))
			release()
			if w := s.get("bob", "/Items/"+films); w.Code != http.StatusNotFound {
				t.Errorf("another viewer's folder = %d %s, want 404", w.Code, w.Body)
			}
			if w := s.get("ada", "/Items/"+homeFolderID(t, 1, "home.unknown")); w.Code != http.StatusNotFound {
				t.Errorf("unknown folder = %d %s, want 404", w.Code, w.Body)
			}
			// That read waited for the new build, which no longer has Films.
			if w := s.get("ada", "/Items/"+films); w.Code != http.StatusNotFound {
				t.Errorf("removed folder = %d %s, want 404", w.Code, w.Body)
			}
		})
	}
}

// Infuse has its own Continue Watching, so it is not listed that folder.
func TestUnlistedHomeFolderIsMissingDuringRebuild(t *testing.T) {
	for _, surface := range []frontend.Frontend{Jellyfin{MachineID: "test"}, Emby{MachineID: "test"}} {
		t.Run(string(surface.Describe().ID), func(t *testing.T) {
			s := newHomeFolderServer(t, surface, frontend.Host{})
			continuing := homeFolderRow("home.continue", "Continue Watching")
			continuing.Purpose, continuing.Layout.Present.RowID = frontend.RowContinue, "row-continue"
			s.setRows(false, continuing, homeFolderRow("home.films", "Trending Films"))
			films := homeFolderID(t, 1, "home.films")
			s.want("/Items?ParentId="+films, "In Trending Films")

			unlisted := func(when string, viewer int64, token string) {
				t.Helper()
				id := homeFolderID(t, viewer, "home.continue")
				if w := s.get(token, "/Items/"+id); w.Code != http.StatusNotFound {
					t.Errorf("%s: %s's folder = %d %s, want 404", when, token, w.Code, w.Body)
				}
				for _, path := range []string{"/Items?ParentId=", "/Items/Latest?ParentId="} {
					if w := s.get(token, path+id); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "In Continue Watching") {
						t.Errorf("%s: %s%s for %s = %d %s, want it empty", when, path, id, token, w.Code, w.Body)
					}
				}
			}
			unlisted("current list", 1, "ada")
			unlisted("current list", 2, "bob")

			release := s.hold()
			s.revision.Add(1)
			started := time.Now()
			unlisted("rebuild", 1, "ada")
			if took := time.Since(started); took >= personalFolderWait {
				t.Errorf("unlisted folders waited %s for the rebuild", took)
			}
			s.want("/Items/"+films, "Trending Films")
			s.want("/Items?ParentId="+films, "In Trending Films")
			s.want("/Items/Latest?ParentId="+films, "In Trending Films")
			// Only the owner is answered from the last list. Others wait.
			time.AfterFunc(2*personalConfigurationWait, release)
			unlisted("rebuild", 2, "bob")
		})
	}
}

func homeFolderUser(t *testing.T) string {
	t.Helper()
	id, err := ids.GUID(ids.User, 1)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestSavedHomeFolderWaitsForItsTitles(t *testing.T) {
	films := homeFolderID(t, 1, "home.films")
	body, err := json.Marshal([]storedPersonalShelf{{Number: personalViewNumber(1, "home.films"), WireID: films, Name: "Trending Films", Kind: "movies", Count: 1}})
	if err != nil {
		t.Fatal(err)
	}
	s := newHomeFolderServer(t, Jellyfin{MachineID: "test"}, frontend.Host{PersonalHomes: savedHomeStore{body: body}})
	release := s.hold()
	s.want("/Items/"+films, "Trending Films")

	time.AfterFunc(2*personalConfigurationWait, release)
	var wg sync.WaitGroup
	for _, path := range []string{"/Items?ParentId=", "/Items/Latest?ParentId="} {
		wg.Go(func() { s.want(path+films, "In Trending Films") })
	}
	wg.Wait()
}

func TestHomeFolderKeepsTitlesWhenRebuildIsIncomplete(t *testing.T) {
	s := newHomeFolderServer(t, Jellyfin{MachineID: "test"}, frontend.Host{})
	films, series := homeFolderID(t, 1, "home.films"), homeFolderID(t, 1, "home.series")
	s.want("/Items?ParentId="+films, "In Trending Films")

	s.setRows(true, homeFolderRow("home.series", "Trending Series"))
	s.revision.Add(1)
	for range 2 {
		s.want("/Items/"+films, "Trending Films")
		s.want("/Items?ParentId="+films, "In Trending Films")
		s.want("/Items?ParentId="+series, "In Trending Series")
	}
}

func TestHomeFolderTitlesFollowPolicy(t *testing.T) {
	s := newHomeFolderServer(t, Jellyfin{MachineID: "test"}, frontend.Host{})
	films := homeFolderID(t, 1, "home.films")
	s.want("/Items?ParentId="+films, "In Trending Films")

	allowed := homeFolderRow("home.films", "Trending Films")
	allowed.Items[0].Title = "Allowed"
	s.setRows(false, allowed)
	release := s.hold()
	s.policy.Add(1)
	time.AfterFunc(2*personalConfigurationWait, release)
	w := s.get("ada", "/Items?ParentId="+films)
	if body := w.Body.String(); !strings.Contains(body, "Allowed") || strings.Contains(body, "In Trending Films") {
		t.Fatalf("titles after a policy change = %s", body)
	}
}

func TestRestrictedHomeFolderDoesNotReuseRevokedIdentity(t *testing.T) {
	for _, surface := range []frontend.Frontend{Jellyfin{MachineID: "test"}, Emby{MachineID: "test"}} {
		t.Run(string(surface.Describe().ID), func(t *testing.T) {
			s := newHomeFolderServer(t, surface, frontend.Host{})
			films := homeFolderID(t, 1, "home.films")
			s.want("/Items?ParentId="+films, "In Trending Films")

			s.setRows(false, homeFolderRow("home.series", "Trending Series"))
			release := s.hold()
			s.policy.Add(1)
			time.AfterFunc(2*personalConfigurationWait, release)
			w := s.get("ada-limited", "/Items/"+films)
			if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "Trending Films") {
				t.Fatalf("folder after access changed = %d %s, want 404", w.Code, w.Body)
			}
		})
	}
}

// Bounded Home reads run in a small pool that the shelf build shares.
func TestBoundedLatestLeavesRoomForShelfBuild(t *testing.T) {
	s := newHomeFolderServer(t, Jellyfin{MachineID: "test"}, frontend.Host{
		PageFreshness: func() frontend.PageFreshness { return frontend.PageFreshness{} },
	})
	rows := make([]frontend.Row, 6)
	for n := range rows {
		rows[n] = homeFolderRow(fmt.Sprintf("home.%d", n), fmt.Sprintf("Row %d", n))
	}
	s.setRows(false, rows...)
	release := s.hold()
	time.AfterFunc(2*personalConfigurationWait, release)
	var wg sync.WaitGroup
	for n := range rows {
		wg.Go(func() {
			ctx := frontend.WithHomeResponseBudget(t.Context(), 5*time.Second)
			w := s.getCtx(ctx, "ada", "/Items/Latest?ParentId="+homeFolderID(t, 1, rows[n].ID))
			if want := "In " + rows[n].Title; !strings.Contains(w.Body.String(), want) {
				t.Errorf("Latest = %d %s, want %q", w.Code, w.Body, want)
			}
		})
	}
	wg.Wait()
}

// Devices that open Home together all wait for their own list of folders.
// Their pages take every build slot, and must not keep the lists from one.
func TestSeveralDevicesGetTheirHomeFoldersTogether(t *testing.T) {
	const devices = 4
	s := newHomeFolderServer(t, Jellyfin{MachineID: "test"}, frontend.Host{PageFreshness: func() frontend.PageFreshness { return frontend.PageFreshness{} }})
	views := s.ViewsFunc
	var asked atomic.Int32
	full := make(chan struct{})
	s.ViewsFunc = func(ctx context.Context, v *frontend.Viewer) ([]frontend.View, error) {
		// The first pages go on together, once they hold all three slots.
		if asked.Add(1) == 3 {
			close(full)
		}
		select {
		case <-full:
		case <-ctx.Done():
		}
		return views(ctx, v)
	}
	var wg sync.WaitGroup
	for n := range devices {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(frontend.WithHomeResponseBudget(t.Context(), 20*time.Second), 21*time.Second)
			defer cancel()
			r := httptest.NewRequest(http.MethodGet, "/UserViews", nil).WithContext(ctx)
			r.Header.Set("X-Emby-Token", "ada")
			r.Header.Set("X-Emby-Device-Id", fmt.Sprint("tv-", n))
			w := httptest.NewRecorder()
			s.inst.Handler().ServeHTTP(w, r)
			if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, "Trending Films") || !strings.Contains(body, "Movies") {
				t.Errorf("device %d: %d %.200s", n, w.Code, body)
			}
		})
	}
	wg.Wait()
}

// Work that a page left out can finish while the page is on its way. The app
// gets that page then, not an empty Home.
func TestHomeViewsAreNotEmptyWhenPendingWorkSettles(t *testing.T) {
	s := newHomeFolderServer(t, Jellyfin{MachineID: "test"}, frontend.Host{PageFreshness: func() frontend.PageFreshness { return frontend.PageFreshness{} }})
	s.setRows(true)
	rows := s.RowsFunc
	s.RowsFunc = func(ctx context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
		defer frontend.HomeWorkSettled()
		return rows(ctx, req)
	}
	w := s.getCtx(frontend.WithHomeResponseBudget(t.Context(), 20*time.Second), "ada", "/UserViews")
	if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, "Movies") {
		t.Fatalf("views = %d %.200s, want the libraries", w.Code, body)
	}
}

// judgedServer says which films the viewer may see now.
type judgedServer struct {
	*homeFolderServer
	forbidden atomic.Bool // film 5
}

func (s *judgedServer) BatchTitles(_ context.Context, _ *frontend.Viewer, keys []frontend.RatingKey) ([]frontend.Title, error) {
	var out []frontend.Title
	for _, key := range keys {
		if key != core.MovieKey(5) || !s.forbidden.Load() {
			out = append(out, frontend.Title{Key: key, Type: core.TypeMovie})
		}
	}
	return out, nil
}

// While titles are written somewhere all the time, the list and the folders are
// there all the same. A title the viewer may not see any more is not, nor is a
// folder that held nothing else.
func TestHomeFoldersAreThereWhileTitlesChange(t *testing.T) {
	for _, surface := range []frontend.Frontend{Jellyfin{MachineID: "test"}, Emby{MachineID: "test"}} {
		for _, withdrawn := range []bool{false, true} {
			var s *judgedServer
			base := newHomeFolderServer(t, surface, frontend.Host{PageFreshness: func() frontend.PageFreshness { return frontend.PageFreshness{} }}, func(b *homeFolderServer) frontend.Experience {
				s = &judgedServer{homeFolderServer: b}
				return s
			})
			films, only := homeFolderRow("home.films", "Trending Films"), homeFolderRow("home.only", "Only Five")
			films.Items = append(films.Items, frontend.Title{Key: core.MovieKey(5), Type: core.TypeMovie, Title: "Film Five"})
			only.Items = films.Items[1:]
			s.setRows(false, films, only)
			rows := base.RowsFunc
			base.RowsFunc = func(ctx context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
				out, err := rows(ctx, req)
				s.policy.Add(1) // a title changes after the rows were read
				s.forbidden.Store(withdrawn)
				return out, err
			}
			ask := func(path string) string {
				w := s.getCtx(frontend.WithHomeResponseBudget(t.Context(), 10*time.Second), "bob", path)
				if w.Code != http.StatusOK {
					t.Errorf("%s = %d", path, w.Code)
				}
				return w.Body.String()
			}
			for range 2 {
				if list := ask("/UserViews"); !strings.Contains(list, "Trending Films") || strings.Contains(list, "Only Five") == withdrawn {
					t.Errorf("%T, withdrawn %t: list %.300s", surface, withdrawn, list)
				}
				if in := ask("/Items/Latest?ParentId=" + homeFolderID(t, 2, "home.films")); !strings.Contains(in, "In Trending Films") || strings.Contains(in, "Film Five") == withdrawn {
					t.Errorf("%T, withdrawn %t: folder %.300s", surface, withdrawn, in)
				}
			}
		}
	}
}

// Two requests for the same list, with a change in between, both get it.
func TestHomeViewsAskedTwiceAcrossAChange(t *testing.T) {
	s := newHomeFolderServer(t, Jellyfin{MachineID: "test"}, frontend.Host{PageFreshness: func() frontend.PageFreshness { return frontend.PageFreshness{} }})
	views := s.ViewsFunc
	reading, release := make(chan struct{}, 8), make(chan struct{})
	s.ViewsFunc = func(ctx context.Context, v *frontend.Viewer) ([]frontend.View, error) {
		reading <- struct{}{}
		<-release
		return views(ctx, v)
	}
	var wg sync.WaitGroup
	ask := func(name string) {
		wg.Go(func() {
			w := s.getCtx(frontend.WithHomeResponseBudget(t.Context(), 20*time.Second), "ada", "/UserViews")
			if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, "Movies") || !strings.Contains(body, "Trending Films") {
				t.Errorf("%s request: %d %.200s", name, w.Code, body)
			}
		})
	}
	ask("first")
	<-reading // its build runs
	s.revision.Add(1)
	ask("second")
	time.Sleep(50 * time.Millisecond) // it has seen the change
	close(release)
	wg.Wait()
}
