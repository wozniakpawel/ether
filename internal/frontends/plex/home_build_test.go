package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// ageHome makes every kept Home older.
func ageHome(s *Server, by time.Duration) {
	c := s.homeCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, e := range c.entries {
		older := *e
		older.builtAt = e.builtAt.Add(-by)
		c.entries[key] = &older
	}
}

// homeQuiet waits until no Home is built any more.
func homeQuiet(s *Server) {
	if idle := s.homeCache().activity.Idle(); idle != nil {
		<-idle
	}
}

// homeBuildFixture serves Homes titled with the number of their build, each of
// which takes takes.
type homeBuildFixture struct {
	srv      *Server
	catalog  batchCatalog
	mu       sync.Mutex // guards what a running build reads
	rev      experience.HomeRevision
	fresh    frontend.PageFreshness
	takes    time.Duration
	user     *frontend.User
	client   string
	strict   bool // rules of their own
	builds   atomic.Int32
	building atomic.Int32
	fail     bool
	during   func() // runs in the middle of the first build
}

func newHomeBuildFixture(t *testing.T) *homeBuildFixture {
	h := &homeBuildFixture{user: &ownerUser, rev: experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0", Ranking: "a"}}
	f := newFixture(func(d *testServerDeps) {
		h.catalog = batchCatalog{d.Catalog.(*fakeCatalog), nil, new(atomic.Int64)}
		d.Catalog = h.catalog
		h.catalog.titles[core.MovieKey(1)] = core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Film", ContentRating: "G", Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)}
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.rev, nil
		}}
	})
	h.srv = f.srv
	h.srv.mutateHost(func(host *frontend.Host) {
		host.PageFreshness = func() frontend.PageFreshness {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.fresh
		}
		host.StrictViewer = func(*frontend.User) bool { return h.strict }
		host.BeginPageBuild = func() func() { h.building.Add(1); return func() { h.building.Add(-1) } }
	})
	return h
}

func (h *homeBuildFixture) changeRev(change func(*experience.HomeRevision)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	change(&h.rev)
}

// get asks for Home with a deadline as the server's own, and returns the build
// it shows, or 0.
func (h *homeBuildFixture) get(t *testing.T, limit time.Duration) (build int, took time.Duration) {
	t.Helper()
	build, took = h.getOnce(t, limit)
	synctest.Wait()
	return build, took
}

func (h *homeBuildFixture) getOnce(t *testing.T, limit time.Duration) (build int, took time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	ctx = withRequest(ctx, &Request{User: h.user, ClientID: h.client, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"})
	w, start := httptest.NewRecorder(), time.Now()
	h.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?count=12", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
		if !wholeHome(ctx) {
			return homeBuild{mc: &model.MediaContainer{}} // it has none of the rows that are built alone
		}
		n := h.builds.Add(1)
		select {
		case <-time.After(h.takes):
		case <-ctx.Done():
			return homeBuild{err: ctx.Err()}
		}
		if n == 1 && h.during != nil {
			h.during()
		}
		if h.fail {
			panic("broken row")
		}
		return homeBuild{mc: &model.MediaContainer{Hub: []model.Hub{{HubIdentifier: "row", Title: fmt.Sprintf("build %d.", n), Metadata: []model.Metadata{{RatingKey: core.MovieKey(1).String(), Title: "Film"}}}}}}
	})
	if _, after, ok := strings.Cut(w.Body.String(), "build "); ok && w.Code == http.StatusOK {
		fmt.Sscanf(after, "%d.", &build)
	}
	return build, time.Since(start)
}

// A Home that takes longer than its request may is not begun again: the next
// request waits for the same build. It counts as a waiting client all the while.
func TestHomeBuildOutlivesItsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		h.takes = 25 * time.Second
		if got, took := h.get(t, 15*time.Second); got != 0 || took != 15*time.Second {
			t.Fatalf("first request: build %d after %s", got, took)
		}
		if h.building.Load() != 1 {
			t.Fatal("the build is not counted once its request has ended")
		}
		if got, took := h.get(t, 15*time.Second); got != 1 || took != 10*time.Second || h.builds.Load() != 1 {
			t.Fatalf("second request: build %d after %s, %d builds", got, took, h.builds.Load())
		}
		if h.building.Load() != 0 {
			t.Fatal("a finished build still counts")
		}
		if got, took := h.get(t, 15*time.Second); got != 1 || took != 0 {
			t.Fatalf("third request: build %d after %s", got, took)
		}
	})
}

// While a new Home takes its time, the finished one is shown unless it is about
// what the viewer may see.
func TestFinishedHomeIsShownWhileANewOneIsBuilt(t *testing.T) {
	const limit = 15 * time.Second
	for _, tc := range []struct {
		name   string
		change func(*homeBuildFixture)
		after  time.Duration // 0: never
	}{
		{"watched", func(h *homeBuildFixture) { h.rev.Viewer = "2.1.1.1.1.1.1.0" }, homeBriefPatience},
		{"the order of the episodes", func(h *homeBuildFixture) { h.fresh.EpisodeOrder++ }, homeBriefPatience},
		{"layout", func(h *homeBuildFixture) { h.fresh.Layout++ }, homeOwnPatience},
		{"the watchlist", func(h *homeBuildFixture) { h.rev.Viewer = "1.1.1.2.1.1.1.0" }, homeOwnPatience},
		{"settings", func(h *homeBuildFixture) { h.fresh.Config++ }, 0},
		{"rights without a name", func(h *homeBuildFixture) { h.rev.ViewerHidden = "9" }, 0},
		{"age", func(h *homeBuildFixture) { h.rev.Ranking = "b"; time.Sleep(homeOldest + time.Minute) }, 0},
		{"hidden", func(h *homeBuildFixture) { h.rev.Viewer = "1.2.1.1.1.1.1.0" }, 0},
		{"not interested", func(h *homeBuildFixture) { h.rev.Viewer = "1.1.1.1.1.2.1.0" }, 0},
		{"viewer rules", func(h *homeBuildFixture) { h.rev.Viewer = "1.1.1.1.1.1.2.0" }, 0},
		{"grants", func(h *homeBuildFixture) { h.fresh.Grants++ }, 0},
		{"accounts and ranking", func(h *homeBuildFixture) { h.fresh.AccountAccess++; h.rev.Ranking = "b" }, 0},
		{"libraries", func(h *homeBuildFixture) { h.fresh.LibraryRights++ }, 0},
		{"safety", func(h *homeBuildFixture) { h.fresh.Safety++ }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHomeBuildFixture(t)
				defer h.srv.Close()
				if got, _ := h.get(t, limit); got != 1 {
					t.Fatalf("no Home to begin with: %d", got)
				}
				tc.change(h)
				h.takes = 20 * time.Second
				want, after := 1, tc.after
				if after == 0 {
					want, after = 0, limit
				}
				if got, took := h.get(t, limit); got != want || took != after {
					t.Errorf("got build %d after %s, want %d after %s", got, took, want, after)
				}
				time.Sleep(h.takes)
				if got, took := h.get(t, limit); got != 2 || took != 0 || h.builds.Load() != 2 {
					t.Errorf("later: build %d after %s, %d builds", got, took, h.builds.Load())
				}
			})
		})
	}
}

// What Ether works out by itself comes with a later opening: the finished Home is
// shown at once, whatever its age. Once it is a minute old, and no sooner, one new Home
// is built behind it, however many open it meanwhile. That goes for everybody.
func TestFinishedHomeIsShownAtOnceWhenOnlyEtherChangedSomething(t *testing.T) {
	kid := frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
	for name, change := range map[string]func(*homeBuildFixture){
		"nothing":                  func(*homeBuildFixture) {},
		"ranking":                  func(h *homeBuildFixture) { h.rev.Ranking = "b" },
		"recommendations":          func(h *homeBuildFixture) { h.rev.Recommendations++ },
		"new release rows":         func(h *homeBuildFixture) { h.rev.AvailabilityRows, h.rev.Ranking = "b", "b" },
		"what can be played":       func(h *homeBuildFixture) { h.fresh.Availability++ },
		"a title was withdrawn":    func(h *homeBuildFixture) { h.rev.MovieHubs.Revocations++ },
		"a title in the catalogue": func(h *homeBuildFixture) { h.rev.MovieHubs.Visibility++; h.rev.Policy++; h.rev.Ranking = "b" },
		"a scan of files":          func(h *homeBuildFixture) { h.fresh.Libraries++ },
		"a friend's new picture":   func(h *homeBuildFixture) { h.fresh.Accounts++; h.rev.Ranking = "b" },
	} {
		for who, user := range map[string]*frontend.User{"owner": &ownerUser, "kid": &kid} {
			for _, age := range []time.Duration{0, time.Hour, 24 * time.Hour} {
				t.Run(fmt.Sprintf("%s/%s/%s", name, who, age), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						h := newHomeBuildFixture(t)
						defer h.srv.Close()
						h.user = user
						h.get(t, 15*time.Second)
						time.Sleep(age)
						change(h)
						h.takes = 20 * time.Second
						builds := int32(1)
						if age > 0 {
							builds = 2
						}
						for range 3 {
							wait := time.Duration(0)
							if age > homeUnchecked {
								wait = homeOwnPatience
							}
							if got, took := h.get(t, 15*time.Second); got != 1 || took != wait || h.builds.Load() != builds {
								t.Errorf("got build %d after %s, %d builds", got, took, h.builds.Load())
							}
							time.Sleep(time.Second)
						}
						time.Sleep(homeRefreshAfter)
						h.get(t, 15*time.Second) // begins the build behind one that was young
						time.Sleep(h.takes + time.Second)
						if got, took := h.get(t, 15*time.Second); got != 2 || took != 0 {
							t.Errorf("later: build %d after %s, %d builds", got, took, h.builds.Load())
						}
					})
				})
			}
		}
	}
}

// A check that takes long because the disk is slow never leads into the longest wait. A
// viewer who may see everything gets the page as it is, anybody else once it is checked.
func TestSlowCheckOfAFinishedHome(t *testing.T) {
	kid := frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
	for _, tc := range []struct {
		name  string
		user  *frontend.User
		disk  time.Duration
		takes time.Duration
		build int
		took  time.Duration
	}{
		{"owner", &ownerUser, 20 * time.Second, time.Minute, 1, homeStoredTime},
		{"owner, soon done", &ownerUser, time.Second, time.Minute, 1, time.Second},
		{"viewer with limits", &kid, 5 * time.Second, time.Minute, 1, 5 * time.Second},
		{"viewer with limits, and a quicker build", &kid, 5 * time.Second, 3 * time.Second, 2, homeCheckPatience + 3*time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHomeBuildFixture(t)
				defer h.srv.Close()
				h.user = tc.user
				h.get(t, 15*time.Second)
				h.changeRev(func(r *experience.HomeRevision) { r.MovieHubs.Revocations++ })
				h.takes = tc.takes
				h.catalog.disk.Store(int64(tc.disk))
				if tc.build == 2 { // the disk is slow for the check alone
					time.AfterFunc(time.Second, func() { h.catalog.disk.Store(0) })
				}
				if got, took := h.getOnce(t, 15*time.Second); got != tc.build || took != tc.took {
					t.Errorf("got build %d after %s, want %d after %s", got, took, tc.build, tc.took)
				}
			})
		})
	}
}

// Continue Watching takes no place from Home, nor from other people.
func TestContinueWatchingHasPlacesOfItsOwn(t *testing.T) {
	c := newHomeCache()
	add := func(viewer int64, small bool) bool {
		work := &homeWork{viewer: viewer, small: small, waiting: 1}
		if !c.nextLocked(work) {
			return false
		}
		c.building[work] = true
		return true
	}
	for viewer := range int64(homeBuildSlots) {
		if !add(viewer, true) || !add(viewer, false) {
			t.Fatalf("viewer %d has to wait", viewer)
		}
	}
	if add(9, true) || add(9, false) {
		t.Error("there is no limit")
	}
}

// The first question of an app begins the build of its Home, if that is of yesterday, and
// the app joins it. Nobody else's is built, and none a second time.
func TestHomeIsBegunWithTheFirstQuestionOfItsApp(t *testing.T) {
	for _, tc := range []struct {
		name   string
		later  time.Duration
		ask    *Request
		builds int32
	}{
		{"a day later", 24 * time.Hour, &Request{User: &ownerUser, ClientID: "tv"}, 2},
		{"an hour later", time.Hour, &Request{User: &ownerUser, ClientID: "tv"}, 1},
		{"another device", 24 * time.Hour, &Request{User: &ownerUser, ClientID: "phone"}, 1},
		{"another viewer", 24 * time.Hour, &Request{User: &frontend.User{ID: 77}, ClientID: "tv"}, 1},
		{"nobody", 24 * time.Hour, &Request{}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHomeBuildFixture(t)
				defer h.srv.Close()
				h.client = "tv"
				h.get(t, 15*time.Second)
				time.Sleep(tc.later)
				h.takes = 2 * time.Second
				for range 3 {
					h.srv.homeAhead(tc.ask)
					synctest.Wait()
				}
				if got := h.builds.Load(); got != tc.builds {
					t.Fatalf("%d builds, want %d", got, tc.builds)
				}
				time.Sleep(1500 * time.Millisecond)
				if tc.builds == 2 {
					if got, took := h.get(t, 15*time.Second); got != 2 || took != 500*time.Millisecond || h.builds.Load() != 2 {
						t.Errorf("got build %d after %s, %d builds", got, took, h.builds.Load())
					}
				}
			})
		})
	}
}

// A finished Home is kept, whatever has happened by the time it is done. On a busy
// server something always has.
func TestHomeIsKeptOnABusyServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		begun := time.Now()
		h.srv.mutateHost(func(host *frontend.Host) {
			host.BrowseBoundary = func(context.Context, time.Time) (time.Time, error) { return begun.Add(time.Second), nil }
		})
		h.takes = 2 * time.Second // a programme is over by then
		h.get(t, 15*time.Second)
		if got, took := h.get(t, 15*time.Second); got != 1 || took != 0 || h.builds.Load() != 1 {
			t.Errorf("got build %d after %s, %d builds", got, took, h.builds.Load())
		}
	})
	for name, note := range map[string]func(context.Context){
		"more rows are ready": func(ctx context.Context) {
			frontend.ReportHomeWorkPending(ctx)
			frontend.HomeWorkSettled()
		},
		"a part could not be read": func(ctx context.Context) { responseexpiry.Note(ctx, time.Now()) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHomeBuildFixture(t)
				defer h.srv.Close()
				h.takes = 10 * time.Millisecond
				h.slowHome(t, 15*time.Second, note)
				time.Sleep(time.Second)
				h.takes = 10 * time.Second
				if rows, _, took := h.slowHome(t, 15*time.Second, note); rows != 10 || took > homeBriefPatience {
					t.Errorf("%d rows after %s", rows, took)
				}
			})
		})
	}
}

// Whoever has watched something, or comes back a day later, gets the new Home if it is
// quick, and does not wait for it otherwise.
func TestNewHomeIsShownWhenItIsQuick(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*homeBuildFixture)
		takes  time.Duration
		want   int
		took   time.Duration
	}{
		{"watched", func(h *homeBuildFixture) { h.rev.Viewer = "2.1.1.1.1.1.1.0" }, 300 * time.Millisecond, 2, 300 * time.Millisecond},
		{"watched, slow", func(h *homeBuildFixture) { h.rev.Viewer = "2.1.1.1.1.1.1.0" }, 700 * time.Millisecond, 1, homeBriefPatience},
		{"a day later", func(*homeBuildFixture) { time.Sleep(24 * time.Hour) }, 900 * time.Millisecond, 2, 900 * time.Millisecond},
		{"a day later, slow", func(*homeBuildFixture) { time.Sleep(24 * time.Hour) }, 9 * time.Second, 1, homeOwnPatience},
		{"five hours later", func(*homeBuildFixture) { time.Sleep(5 * time.Hour) }, 900 * time.Millisecond, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHomeBuildFixture(t)
				defer h.srv.Close()
				h.get(t, 15*time.Second)
				tc.change(h)
				h.takes = tc.takes
				if got, took := h.get(t, 15*time.Second); got != tc.want || took != tc.took {
					t.Errorf("got build %d after %s, want %d after %s", got, took, tc.want, tc.took)
				}
			})
		})
	}
}

// Neither the end of a scan nor a friend's picture takes a Home away while it is built.
func TestHomeBuildOutlivesWhatIsNoRight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		h.takes = 2 * time.Second
		h.during = func() { h.fresh.Libraries++; h.fresh.Accounts++ }
		if got, took := h.get(t, 15*time.Second); got != 1 || took != h.takes {
			t.Errorf("got build %d after %s", got, took)
		}
	})
}

// Rights that change while a Home is built make it useless for everybody.
func TestHomeBuiltUnderOldRightsIsNotShown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		h.takes = 2 * time.Second
		h.during = func() { h.fresh.Grants++ }
		if got, took := h.get(t, 15*time.Second); got != 2 || took != 4*time.Second {
			t.Errorf("got build %d after %s", got, took)
		}
	})
}

// While titles are written somewhere all the time, a viewer with limits gets the
// Home that was built for them, and that one again.
func TestHomeOfAViewerWithLimitsEndsWhileTitlesChange(t *testing.T) {
	kid := frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
	friend := frontend.User{ID: 4, Username: "friend", AllowedLibraries: []core.LibraryID{1, 2}}
	for _, user := range []*frontend.User{&kid, &friend} {
		synctest.Test(t, func(t *testing.T) {
			h := newHomeBuildFixture(t)
			defer h.srv.Close()
			h.user, h.takes = user, 2*time.Second
			stop := make(chan struct{})
			go func() {
				for {
					select {
					case <-stop:
						return
					case <-time.After(200 * time.Millisecond):
						h.changeRev(func(r *experience.HomeRevision) { r.Policy++; r.MovieHubs.Visibility++ })
					}
				}
			}()
			defer close(stop)
			for _, wait := range []time.Duration{h.takes, 0, 0} {
				if got, took := h.get(t, 15*time.Second); got != 1 || took != wait {
					t.Errorf("%s: got build %d after %s, want build 1 after %s", user.Username, got, took, wait)
				}
				time.Sleep(time.Second)
			}
			// A change of their own rights makes any Home useless, also one on its way.
			lose := func() {
				h.mu.Lock()
				defer h.mu.Unlock()
				h.fresh.Grants++
			}
			lose()
			time.AfterFunc(time.Second, lose)
			if got, _ := h.get(t, 15*time.Second); got != 3 {
				t.Errorf("%s: got build %d after their rights changed, want 3", user.Username, got)
			}
		})
	}
}

func TestFailedOrClosedHomeBuildEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		h.fail = true
		if got, _ := h.get(t, 15*time.Second); got != 0 {
			t.Error("a broken build was shown")
		}
		h.fail = false
		if got, _ := h.get(t, 15*time.Second); got != 2 {
			t.Errorf("after a broken build: %d", got)
		}
		h.rev.Ranking, h.takes = "c", time.Hour
		h.get(t, time.Second)
		start := time.Now()
		h.srv.Close()
		if waited := time.Since(start); waited != 0 || h.building.Load() != 0 {
			t.Errorf("Close waited %s for a build, %d still count", waited, h.building.Load())
		}
	})
}

// Rights that change while the request waits for the new Home count for the old
// one too.
func TestFinishedHomeIsNotShownAfterALock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		h.get(t, 15*time.Second)
		h.takes = 20 * time.Second
		h.fresh.Layout++
		h.srv.mutateHost(func(host *frontend.Host) {
			start, locked := time.Now(), h.fresh
			locked.Grants++
			host.PageFreshness = func() frontend.PageFreshness {
				if time.Since(start) >= time.Second {
					return locked
				}
				return h.fresh
			}
		})
		if got, _ := h.get(t, 15*time.Second); got != 0 {
			t.Errorf("build %d was shown after a lock", got)
		}
	})
}

// One failed check that may be about rights rules the stored Home out, whatever
// else failed before it.
func TestAnyOtherFailedCheckRulesTheFinishedHomeOut(t *testing.T) {
	ctx, expiry := responseexpiry.Track(t.Context(), nil)
	expiry.MarkPartial()
	e := homeEntry{builtAt: time.Now(), checks: expiry.Checks()}
	frontend.HomeWorkSettled()
	e.partial = true
	if use, no := e.use(ctx, e.hard, time.Now()); no != "" || use.wait != homeBriefPatience {
		t.Errorf("more rows are ready: %+v, %s", use, no)
	}
	e.checks = append(e.checks, func(context.Context) bool { return false })
	if _, no := e.use(ctx, e.hard, time.Now()); no == "" {
		t.Error("only the first failed check was looked at")
	}
}

// The apps of one viewer leave room for everybody else, and one that waits for
// its turn holds nothing.
func TestOneViewerDoesNotTakeEveryHomeSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newHomeCache()
		person := func(viewer int64) *homeWork { return &homeWork{viewer: viewer, waiting: 1} }
		works := []*homeWork{person(1), person(1), person(2)}
		for _, work := range works[:homeViewerBuilds] {
			if err := c.enter(t.Context(), work); err != nil {
				t.Fatal(err)
			}
		}
		short, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := c.enter(short, person(1)); err == nil {
			t.Fatal("the viewer got another place")
		}
		if err := c.enter(t.Context(), works[2]); err != nil || len(c.building) != homeBuildSlots {
			t.Fatalf("another viewer: %v, %d places taken", err, len(c.building))
		}
		for _, work := range works {
			c.leave(work)
		}
		if len(c.building) != 0 || len(c.line) != 0 {
			t.Fatalf("left behind: %d building, %d in line", len(c.building), len(c.line))
		}
	})
}

// A build nobody waits for any more never keeps a person waiting. It stops at its
// next row while people need the places, and goes on later.
func TestPeopleComeBeforeBuildsNobodyWaitsFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newHomeCache()
		var left []*homeWork
		for viewer := range int64(homeBuildSlots) { // their clients have gone meanwhile
			work := &homeWork{viewer: viewer, waiting: 1}
			if err := c.enter(t.Context(), work); err != nil {
				t.Fatal(err)
			}
			left = append(left, work)
		}
		has := func(work *homeWork) bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.building[work]
		}
		for _, work := range left {
			work.waiting = 0
		}
		var people []*homeWork
		start := time.Now()
		for viewer := range int64(homeBuildSlots) {
			work := &homeWork{viewer: 10 + viewer, waiting: 1}
			if err := c.enter(t.Context(), work); err != nil {
				t.Fatal(err)
			}
			people = append(people, work)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("people waited %s", waited)
		}
		// Each stops at its next row, and leaves its place when it goes on.
		var resumed atomic.Int32
		var wg sync.WaitGroup
		for _, work := range left {
			wg.Go(func() {
				clock := newHomeClock(func() {})
				defer clock.stop()
				homeStep(context.WithValue(t.Context(), homeStepsKey{}, &homeSteps{c: c, work: work, clock: clock}))
				resumed.Add(1)
				time.Sleep(time.Minute)
				c.leave(work)
			})
		}
		time.Sleep(time.Minute)
		if resumed.Load() != 0 || has(left[0]) || has(left[1]) || has(left[2]) {
			t.Fatalf("%d went on beside people", resumed.Load())
		}
		for _, work := range people {
			c.leave(work)
		}
		time.Sleep(time.Second)
		if resumed.Load() != homeBehindBuilds {
			t.Fatalf("%d went on at once, want %d", resumed.Load(), homeBehindBuilds)
		}
		wg.Wait()
		if resumed.Load() != int32(len(left)) {
			t.Fatalf("only %d went on", resumed.Load())
		}
	})
}

// People get their places in the order they came. One whose viewer has enough of
// them already keeps nobody behind them waiting.
func TestPeopleGetPlacesInTheOrderTheyCame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newHomeCache()
		var mu sync.Mutex
		var order []int
		var wg sync.WaitGroup
		for i, viewer := range []int64{1, 1, 1, 2, 3, 4, 5, 6, 7} {
			wg.Go(func() {
				work := &homeWork{viewer: viewer, waiting: 1}
				if err := c.enter(t.Context(), work); err != nil {
					t.Error(err)
				}
				mu.Lock()
				order = append(order, i)
				mu.Unlock()
				time.Sleep(time.Duration(1000+7*i) * time.Millisecond)
				c.leave(work)
			})
			time.Sleep(time.Millisecond)
		}
		wg.Wait()
		// The third of viewer 1 waits for one of theirs, not for the others.
		if got := fmt.Sprint(order); got != "[0 1 3 2 4 5 6 7 8]" {
			t.Errorf("places in the order %s", got)
		}
	})
}

// Time spent in line does not shorten the first rows, but half of what is left
// of the request always stays.
func TestSlowHomeCountsFromItsPlace(t *testing.T) {
	c, now := newHomeCache(), time.Now()
	for left, want := range map[time.Duration]time.Duration{
		15 * time.Second: 13 * time.Second, time.Minute: homeCutAfter, 9 * time.Second: 7 * time.Second, 4 * time.Second: 3 * time.Second, -time.Second: homeCutAfter,
	} {
		if got := c.cutAt(&homeWork{until: now.Add(left)}, now).Sub(now); got != want {
			t.Errorf("%s left: first rows after %s, want %s", left, got, want)
		}
	}
	if got := c.cutAt(&homeWork{}, now).Sub(now); got != homeCutAfter {
		t.Errorf("no limit: %s", got)
	}
}

// The time a build lets others go first does not count towards its end.
func TestHomeBuildCeilingCountsOnlyWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, work := newHomeCache(), &homeWork{viewer: 1}
		var ended atomic.Bool
		if err := c.enter(t.Context(), work); err != nil {
			t.Fatal(err)
		}
		clock := newHomeClock(func() { ended.Store(true) })
		time.Sleep(homeBuildCeiling - time.Minute)
		var people []*homeWork
		for viewer := range int64(homeBuildSlots) {
			people = append(people, &homeWork{viewer: 10 + viewer, waiting: 1})
			if err := c.enter(t.Context(), people[viewer]); err != nil {
				t.Fatal(err)
			}
		}
		time.AfterFunc(10*time.Minute, func() {
			for _, person := range people {
				c.leave(person)
			}
		})
		start := time.Now()
		homeStep(context.WithValue(t.Context(), homeStepsKey{}, &homeSteps{c: c, work: work, clock: clock}))
		if waited := time.Since(start); waited < 10*time.Minute || ended.Load() {
			t.Fatalf("stood still for %s, ended %t", waited, ended.Load())
		}
		time.Sleep(59 * time.Second)
		synctest.Wait()
		if ended.Load() {
			t.Fatal("ended before its time")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if !ended.Load() {
			t.Fatal("it never ends")
		}
	})
}

// slowHome asks for a Home of ten rows, each of which takes a while. note may say
// something about the screen while it is built.
func (h *homeBuildFixture) slowHome(t *testing.T, limit time.Duration, note ...func(context.Context)) (rows int, header http.Header, took time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	ctx = withRequest(ctx, &Request{User: h.user, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"})
	w, start := httptest.NewRecorder(), time.Now()
	h.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?count=12", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
		mc := &model.MediaContainer{}
		if !wholeHome(ctx) {
			return homeBuild{mc: mc}
		}
		h.builds.Add(1)
		for i := 0; i < 10 && homeStep(ctx); i++ {
			h.mu.Lock()
			takes := h.takes
			h.mu.Unlock()
			select {
			case <-time.After(takes):
			case <-ctx.Done():
				return homeBuild{mc: mc}
			}
			mc.Hub = append(mc.Hub, model.Hub{HubIdentifier: fmt.Sprint("row", i), Metadata: []model.Metadata{{RatingKey: core.MovieKey(1).String(), Title: "Film"}}})
		}
		for _, note := range note {
			note(ctx)
		}
		return homeBuild{mc: mc}
	})
	took = time.Since(start)
	if w.Code == http.StatusOK {
		rows = strings.Count(w.Body.String(), `"hubIdentifier"`)
	}
	return rows, w.Header(), took
}

// A Home that takes long shows its first rows in time. The rest is there at one
// of the next openings, and the first rows are never taken for the whole.
func TestSlowHomeShowsItsFirstRowsInTime(t *testing.T) {
	const limit = 15 * time.Second
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		h.takes = 1900 * time.Millisecond
		rows, header, took := h.slowHome(t, limit)
		if rows != 7 || took != 7*h.takes || header.Get("X-Ether-Home-Partial") == "" || header.Get("Cache-Control") != "no-store" {
			t.Fatalf("first opening: %d rows after %s, %v", rows, took, header)
		}
		if len(h.srv.homeCache().entries) != 0 {
			t.Fatal("the first rows were stored")
		}
		time.Sleep(5 * time.Second)
		if rows, _, took := h.slowHome(t, limit); rows != 7 || took != homeCutAfter {
			t.Fatalf("while the rest is built: %d rows after %s", rows, took)
		}
		time.Sleep(5 * time.Second)
		if rows, header, took := h.slowHome(t, limit); rows != 10 || took != 0 || header.Get("X-Ether-Home-Partial") != "" || h.builds.Load() != 2 {
			t.Fatalf("afterwards: %d rows after %s, %d builds, %v", rows, took, h.builds.Load(), header)
		}
		// The whole one from before is better than the first rows of a new one.
		h.changeRev(func(r *experience.HomeRevision) { r.Viewer = "2.1.1.1.1.1.1.0" })
		if rows, _, took := h.slowHome(t, limit); rows != 10 || took != homeBriefPatience {
			t.Fatalf("after a change: %d rows after %s", rows, took)
		}
	})
}

// The first rows are not shown to somebody whose rights changed since.
func TestFirstRowsAreNotShownAfterALock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		h.takes = 1900 * time.Millisecond
		h.slowHome(t, 15*time.Second)
		h.mu.Lock()
		h.fresh.Grants++
		h.mu.Unlock()
		if _, _, took := h.slowHome(t, 15*time.Second); took != 7*h.takes || h.builds.Load() < 3 {
			t.Errorf("answered after %s, %d builds: these are the rows from before", took, h.builds.Load())
		}
	})
}

// Whoever waits when a build has used up its time gets the first rows, not an error.
func TestFirstRowsAreShownWhenTheBuildEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		h.takes = 1900 * time.Millisecond
		start := time.Now()
		if rows, _, _ := h.slowHome(t, 15*time.Second); rows != 7 {
			t.Fatalf("first opening: %d rows", rows)
		}
		h.mu.Lock()
		h.takes = time.Hour
		h.mu.Unlock()
		time.Sleep(homeBuildCeiling - time.Since(start) - time.Second)
		rows, header, took := h.slowHome(t, 15*time.Second)
		if rows != 7 || took > 2*time.Second || header.Get("X-Ether-Home-Partial") == "" || h.builds.Load() != 2 {
			t.Errorf("%d rows after %s, %d builds, %v", rows, took, h.builds.Load(), header)
		}
		synctest.Wait()
		c := h.srv.homeCache()
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.builds) != 0 {
			t.Error("the build goes on")
		}
	})
}

// Somebody who comes later gets the first rows only while they could be shown if
// they were a stored screen.
func TestFirstRowsAreCheckedForWhoComesLater(t *testing.T) {
	const limit = 15 * time.Second
	for _, tc := range []struct {
		name string
		note func(ctx context.Context, failed func(context.Context) bool)
		want bool
	}{
		{"nothing", func(context.Context, func(context.Context) bool) {}, true},
		{"a check that may be about rights", func(ctx context.Context, holds func(context.Context) bool) {
			responseexpiry.From(ctx).Depend(responseexpiry.Checks{holds})
		}, false},
		{"its time is over", func(ctx context.Context, _ func(context.Context) bool) {
			responseexpiry.Note(ctx, time.Now().Add(time.Second))
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHomeBuildFixture(t)
				defer h.srv.Close()
				h.takes = 4400 * time.Millisecond
				var broken atomic.Bool
				note := func(ctx context.Context) { tc.note(ctx, func(context.Context) bool { return !broken.Load() }) }
				if rows, _, _ := h.slowHome(t, limit, note); rows != 3 {
					t.Fatalf("first opening: %d rows", rows)
				}
				broken.Store(true)
				time.Sleep(5 * time.Second)
				if rows, _, took := h.slowHome(t, limit, note); (rows != 0) != tc.want {
					t.Errorf("second opening: %d rows after %s", rows, took)
				}
			})
		})
	}
}

// Rows that are not ready are waited for. The apps would not show them before Home is
// opened again.
func TestHomeWaitsForRowsThatAreNotReady(t *testing.T) {
	const limit = 15 * time.Second
	for _, tc := range []struct {
		name  string
		ready time.Duration // 0: never
		note  func(context.Context)
		took  time.Duration
		short bool
	}{
		{"ready in time", 3 * time.Second, frontend.ReportHomeWorkPending, 3 * time.Second, false},
		{"never ready", 0, frontend.ReportHomeWorkPending, homeCutAfter, true},
		{"enough rows, better ones in half a minute", 0, core.ReportHomeWorkLater, 0, true},
		{"a read that fails for a while", 3 * time.Second, func(ctx context.Context) { responseexpiry.Note(ctx, time.Now()) }, 6 * time.Second, false},
		{"a row that never can be read", 0, func(ctx context.Context) { homeRowLeftOut(ctx, 0) }, homeCutAfter, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHomeBuildFixture(t)
				defer h.srv.Close()
				h.takes = time.Millisecond
				var ready atomic.Bool
				if tc.ready > 0 {
					time.AfterFunc(tc.ready, func() { ready.Store(true); frontend.HomeWorkSettled() })
				}
				note := func(ctx context.Context) {
					if !ready.Load() {
						tc.note(ctx)
					}
				}
				_, header, took := h.slowHome(t, limit, note)
				if short := header.Get("X-Ether-Home-Partial") != ""; short != tc.short || took < tc.took || took > tc.took+500*time.Millisecond {
					t.Errorf("first opening: after %s, short %t", took, short)
				}
				if h.builds.Load() > 5 {
					t.Errorf("%d builds", h.builds.Load())
				}
				// Nobody waits for them again.
				time.Sleep(time.Second)
				if rows, _, took := h.slowHome(t, limit, note); rows != 10 || took > homeBriefPatience {
					t.Errorf("second opening: %d rows after %s", rows, took)
				}
			})
		})
	}
}

// Rows become ready while a short Home is waited for, the last ones just before the time
// is up. The build that has them is waited for a moment longer, and it is begun as soon
// as they are there.
func TestLastRowsBeforeTheTimeIsUpAreShown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		h.takes = time.Millisecond
		var ready atomic.Bool
		for _, at := range []time.Duration{8 * time.Second, 9 * time.Second, 11 * time.Second} {
			time.AfterFunc(at, frontend.HomeWorkSettled)
		}
		time.AfterFunc(11*time.Second, func() {
			ready.Store(true)
			h.mu.Lock()
			h.takes = 200 * time.Millisecond // two seconds for all ten rows
			h.mu.Unlock()
		})
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		ctx = withRequest(ctx, &Request{User: h.user, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"})
		w, start := httptest.NewRecorder(), time.Now()
		h.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?count=12", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
			mc, rows := &model.MediaContainer{}, 6
			if ready.Load() {
				rows = 9
			}
			for i := 0; i < rows && homeStep(ctx); i++ {
				h.mu.Lock()
				takes := h.takes
				h.mu.Unlock()
				time.Sleep(takes)
				mc.Hub = append(mc.Hub, model.Hub{HubIdentifier: fmt.Sprint("row", i), Metadata: []model.Metadata{{RatingKey: core.MovieKey(1).String(), Title: "Film"}}})
			}
			if rows < 9 {
				frontend.ReportHomeWorkPending(ctx)
			}
			return homeBuild{mc: mc}
		})
		if rows, took := strings.Count(w.Body.String(), `"hubIdentifier"`), time.Since(start); rows != 9 || took > homeCutAfter+homeLateRows {
			t.Errorf("%d rows after %v, HTTP %d", rows, took, w.Code)
		}
	})
}

// A whole Home that cannot be shown any more does not keep a newer unfinished one
// from being stored. Otherwise everybody waited for a build at every opening.
func TestUnfinishedHomeReplacesOneThatCannotBeShown(t *testing.T) {
	for _, stillRight := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			h := newHomeBuildFixture(t)
			defer h.srv.Close()
			var right atomic.Bool
			right.Store(true)
			pending := false
			note := func(ctx context.Context) {
				if pending {
					frontend.ReportHomeWorkPending(ctx)
				} else {
					responseexpiry.From(ctx).Depend(responseexpiry.Checks{func(context.Context) bool { return right.Load() }})
				}
			}
			if _, header, _ := h.slowHome(t, 15*time.Second, note); header.Get("X-Ether-Home-Partial") != "" {
				t.Fatal("the first Home is not whole")
			}
			pending = true
			right.Store(stillRight)
			for range 5 {
				time.Sleep(10 * time.Second)
				h.slowHome(t, 15*time.Second, note)
			}
			want := int32(2)
			if stillRight {
				want = 1
			}
			if got := h.builds.Load(); got != want {
				t.Errorf("whole Home still right %t: %d builds, want %d", stillRight, got, want)
			}
		})
	}
}

// The rows of a screen are done from the top, whichever library brings them, and
// the pieces of a row together.
func TestHomeRowsAreDoneFromTheTop(t *testing.T) {
	places := []homePagePlace{{"home.continue", -1, ""}, {"a", 0, ""}, {"c", 1, ""}, {"d", 2, ""}, {"b", 0, ""}, {"a", 1, ""}, {"d", 2, ""}, {"e", 3, ""}, {"f", 4, ""}, {"g", 5, ""}}
	groups := homeRowGroups(t.Context(), places)
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		defer f.srv.Close()
		pr := &Request{User: &ownerUser}
		now := time.Now()
		ctx := context.WithValue(withRequest(t.Context(), pr), homePluginReadKey{}, &atomic.Bool{})
		ctx = context.WithValue(ctx, homeStepsKey{}, &homeSteps{c: newHomeCache(), work: &homeWork{waiting: 1}, started: now.Add(-time.Second), end: now.Add(time.Second)})
		var order []string
		pages := make([]hubRender, len(places))
		rows := f.srv.paintHomeRows(ctx, pr, 0, pages, groups, func(_ context.Context, i int) hubRender {
			order = append(order, places[i].row)
			time.Sleep(time.Second)
			return hubRender{paint: func(context.Context) model.Hub { return model.Hub{HubIdentifier: places[i].row} }}
		})
		// The time is up after the first row, but homeRowsAlways are shown.
		if got := strings.Join(order, " "); got != "home.continue a a b c d d e" {
			t.Errorf("order %s", got)
		}
		for i, row := range rows {
			if missing := places[i].row == "f" || places[i].row == "g"; (row.HubIdentifier == "") != missing {
				t.Errorf("row %s: %q", places[i].row, row.HubIdentifier)
			}
		}
	})
}

// One read of a cold disk lasts longer than all the time that is left. The rows from
// before are shown in time, and nothing of the one that was cut off, whether it hangs
// while it is prepared or while it is painted. When the build was quick until then, the
// rows beside it are there as well.
func TestOneSlowReadDoesNotKeepTheOtherRows(t *testing.T) {
	var places []homePagePlace
	for i := range 9 {
		places = append(places, homePagePlace{fmt.Sprint("row", i), i, ""})
	}
	for _, tc := range []struct {
		before     time.Duration // painting begins
		above      int
		hangs      int
		inPrepare  bool
		least, end int // rows at least, and seconds at most
	}{
		{0, 0, 7, false, 7, 14}, {400 * time.Millisecond, 0, 7, false, 7, 14}, {time.Second, 0, 7, false, 6, 14}, {time.Second, 1, 7, false, 0, 14},
		{0, 0, 6, true, 8, 10}, {400 * time.Millisecond, 0, 7, true, 8, 10}, {time.Second, 0, 7, true, 6, 14},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			pr := &Request{User: &ownerUser}
			start := time.Now()
			steps := &homeSteps{c: newHomeCache(), work: &homeWork{waiting: 1}, started: start, end: start.Add(homeCutAfter)}
			steps.painted.Store(tc.above > 0)
			ctx := context.WithValue(withRequest(t.Context(), pr), homePluginReadKey{}, &atomic.Bool{})
			ctx = context.WithValue(ctx, homeStepsKey{}, steps)
			time.Sleep(tc.before)
			read := func(ctx context.Context, hangs bool) {
				takes := 20 * time.Millisecond
				if hangs {
					takes = time.Minute
				}
				select {
				case <-time.After(takes):
				case <-ctx.Done():
				}
			}
			rows := f.srv.paintHomeRows(ctx, pr, tc.above, make([]hubRender, len(places)), homeRowGroups(ctx, places), func(ctx context.Context, i int) hubRender {
				read(ctx, tc.inPrepare && i == tc.hangs)
				return hubRender{paint: func(ctx context.Context) model.Hub {
					read(ctx, !tc.inPrepare && i == tc.hangs)
					return model.Hub{HubIdentifier: places[i].row}
				}}
			})
			shown, took := paintedGroups(rows, homeRowGroups(ctx, places)), time.Since(start)
			if shown < tc.least || took > time.Duration(tc.end)*time.Second || !steps.cut.Load() || rows[tc.hangs].HubIdentifier != "" {
				t.Errorf("%+v: %d rows after %v, cut %t, %q", tc, shown, took, steps.cut.Load(), rows[tc.hangs].HubIdentifier)
			}
		})
	}
}

// The rows share a read that is slow but ends, such as the viewer's rules. Nobody begins
// it again, and all of them are shown, also when it ends just as the time is up.
func TestRowsWaitForAReadTheyShare(t *testing.T) {
	var places []homePagePlace
	for i := range 9 {
		places = append(places, homePagePlace{fmt.Sprint("row", i), i, ""})
	}
	for _, takes := range []time.Duration{5 * time.Second, homeCutAfter - 50*time.Millisecond, homeCutAfter + time.Second/2} {
		synctest.Test(t, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			pr := &Request{User: &ownerUser}
			start, asked := time.Now(), 0
			steps := &homeSteps{c: newHomeCache(), work: &homeWork{waiting: 1}, started: start, end: start.Add(homeCutAfter)}
			ctx := context.WithValue(withRequest(t.Context(), pr), homePluginReadKey{}, &atomic.Bool{})
			ctx = reqmemo.WithPageSnapshot(context.WithValue(ctx, homeStepsKey{}, steps))
			rows := f.srv.paintHomeRows(ctx, pr, 0, make([]hubRender, len(places)), homeRowGroups(ctx, places), func(_ context.Context, i int) hubRender {
				return hubRender{paint: func(ctx context.Context) model.Hub {
					if _, err := reqmemo.Snapshot(ctx, "rules", func() (int, error) {
						asked++
						select {
						case <-time.After(takes):
							return 1, nil
						case <-ctx.Done():
							return 0, ctx.Err()
						}
					}); err != nil {
						return model.Hub{}
					}
					return model.Hub{HubIdentifier: places[i].row}
				}}
			})
			if shown, took := paintedGroups(rows, homeRowGroups(ctx, places)), time.Since(start); shown != len(places) || took != takes || asked != 1 {
				t.Errorf("%d rows after %v, the read was begun %d times", shown, took, asked)
			}
		})
	}
}

// A part that hangs is cut off. It says that its read failed, as the real ones do. Whoever
// asks a little later gets the rows that were ready all the same.
func TestSecondOpeningAfterACut(t *testing.T) {
	for name, says := range map[string]func(context.Context){
		"nothing": func(context.Context) {}, "it ends now": func(ctx context.Context) { responseexpiry.Note(ctx, time.Now()) },
		"left out": func(ctx context.Context) { homeRowLeftOut(ctx, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHomeBuildFixture(t)
				defer h.srv.Close()
				for range 2 {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					ctx = withRequest(ctx, &Request{User: h.user, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"})
					w, start := httptest.NewRecorder(), time.Now()
					h.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?count=12", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
						mc := &model.MediaContainer{}
						for i := range homeRowsAlways {
							mc.Hub = append(mc.Hub, model.Hub{HubIdentifier: fmt.Sprint("row", i), Metadata: []model.Metadata{{RatingKey: core.MovieKey(1).String(), Title: "Film"}}})
						}
						homeRowsPainted(ctx)
						if part, done, ok := homePart(ctx); ok {
							select {
							case <-time.After(time.Minute):
							case <-part.Done():
								says(part)
							}
							if done() {
								mc.Hub = append(mc.Hub, model.Hub{HubIdentifier: "late"})
							}
						}
						return homeBuild{mc: mc}
					})
					cancel()
					if rows := strings.Count(w.Body.String(), `"hubIdentifier"`); w.Code != http.StatusOK || rows != homeRowsAlways || time.Since(start) > homeCutAfter+time.Second {
						t.Errorf("%d, %d rows after %v", w.Code, rows, time.Since(start))
					}
					time.Sleep(5 * time.Second)
				}
			})
		})
	}
}

// Every change to a title of the catalogue counts as a loss somewhere. It keeps
// neither the finished Home from a viewer without limits nor a build from ending,
// but it may be the title a viewer with limits must no longer see.
func TestCatalogueLossKeepsHome(t *testing.T) {
	const limit = 15 * time.Second
	kid := frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
	friend := frontend.User{ID: 4, Username: "friend", AllowedLibraries: []core.LibraryID{1}}
	for _, tc := range []struct {
		name   string
		user   *frontend.User
		strict bool
		change func(*experience.HomeRevision)
	}{
		{"no limits", &ownerUser, false, func(r *experience.HomeRevision) { r.MovieHubs.Visibility++ }},
		// It may be a title on the page.
		{"no limits, withdrawn", &ownerUser, false, func(r *experience.HomeRevision) { r.ShowHubs.Revocations++ }},
		{"own rules", &ownerUser, true, func(r *experience.HomeRevision) { r.MovieHubs.Visibility++ }},
		{"age limit", &kid, false, func(r *experience.HomeRevision) { r.MovieHubs.Visibility++ }},
		{"age limit, policy", &kid, false, func(r *experience.HomeRevision) { r.Policy++ }},
		// The title that left the only library a friend may see.
		{"a list of libraries, contents", &friend, false, nil},
		{"own rules, contents", &ownerUser, true, nil},
		{"no limits, contents", &ownerUser, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHomeBuildFixture(t)
				defer h.srv.Close()
				h.user, h.strict = tc.user, tc.strict
				change := func() { h.changeRev(tc.change) }
				if tc.change == nil {
					change = func() {
						h.mu.Lock()
						defer h.mu.Unlock()
						h.fresh.Libraries++
					}
				}
				// The very first build goes on through a loss while nobody waits.
				h.takes = 20 * time.Second
				if got, _ := h.get(t, limit); got != 0 {
					t.Fatalf("build %d before it was done", got)
				}
				change()
				got, took := h.get(t, limit)
				if got != 1 || took != 5*time.Second {
					t.Fatalf("second request: build %d after %s", got, took)
				}
				// The finished one is shown, and the slow new one is there next time.
				change()
				time.Sleep(homeRefreshAfter)
				if got, took := h.get(t, limit); got != 1 || took != 0 {
					t.Errorf("finished Home: build %d after %s", got, took)
				}
				change()
				time.Sleep(10 * time.Second)
				h.get(t, limit)
				time.Sleep(limit)
				if h.builds.Load() != 2 {
					t.Errorf("%d builds, want the second to go on through another loss", h.builds.Load())
				}
				if got, _ := h.get(t, limit); got != 2 {
					t.Errorf("the second build is not shown: %d", got)
				}
			})
		})
	}
}

type batchCatalog struct {
	*fakeCatalog
	owned map[core.RatingKey]core.Title // a file of its own, but no release yet
	disk  *atomic.Int64                 // how long a read takes, if set
}

func (c batchCatalog) SessionTitles(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	out := map[core.RatingKey]core.Title{}
	for _, k := range keys {
		if t, ok := c.owned[k]; ok {
			out[k] = t
		}
	}
	return out, nil
}

func (c batchCatalog) CachedGetMany(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	if c.disk != nil && c.disk.Load() > 0 {
		select {
		case <-time.After(time.Duration(c.disk.Load())):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[core.RatingKey]core.Title{}
	for _, k := range keys {
		if t, ok := c.titles[k]; ok {
			out[k] = t
		}
	}
	return out, nil
}

// onNowLineup is what a viewer may see on Live TV now: the first channel shows a
// programme, and the others have no guide.
type onNowLineup struct {
	discoveryLineup
	channels []string
	start    time.Time
	err      error
	meet     func()
}

func (l *onNowLineup) LiveOnNow(_ context.Context, _ *frontend.Viewer, now time.Time, ids []string) (channels []frontend.LiveTVChannel, programmes []frontend.LiveTVProgramme, err error) {
	if l.meet != nil {
		l.meet()
	}
	for _, id := range ids {
		if !slices.Contains(l.channels, id) {
			continue
		}
		channels = append(channels, frontend.LiveTVChannel{ID: id})
		if id == "one" {
			programmes = append(programmes, frontend.LiveTVProgramme{ID: "p", ChannelID: id, Start: l.start, End: now.Add(time.Hour)})
		}
	}
	return channels, programmes, l.err
}

// Two apps that open Home at once both get the finished one.
func TestFinishedHomeIsCheckedForTwoAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		h.strict = true
		// Both are at the check before one of them is through.
		var check sync.WaitGroup
		check.Add(2)
		h.srv.setLiveTV(&onNowLineup{channels: []string{"two"}, meet: func() { check.Done(); check.Wait() }})
		h.srv.setTestSubscription(true)
		e := &homeEntry{outcome: homeComplete, builtAt: time.Now(), usedAt: time.Now(), shows: homeShows{collected: true, live: []homeAiring{{channel: "two"}}}, body: []byte("build 7. \"hubIdentifier\""),
			build: func(context.Context, *http.Request) homeBuild {
				return homeBuild{mc: &model.MediaContainer{}, skipCache: true}
			}}
		ctx := withRequest(t.Context(), &Request{User: h.user, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"})
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?count=12", nil)
		pr := FromContext(ctx)
		e.hard = h.srv.homeResponseStamps(ctx, pr, h.rev, "hubs/promoted")
		e.key, e.route = h.srv.homeKey("hubs/promoted", r, pr), "hubs/promoted"
		c := h.srv.homeCache()
		c.entries[e.key] = e
		h.changeRev(func(r *experience.HomeRevision) { r.Policy++; r.MovieHubs.Visibility++ })
		var both sync.WaitGroup
		for range 2 {
			both.Go(func() {
				if got, took := h.getOnce(t, 15*time.Second); got != 7 || took != 0 {
					t.Errorf("got build %d after %s", got, took)
				}
			})
		}
		both.Wait()
	})
}

// A finished Home stays for a viewer with limits while titles change, as long as
// they may see all it shows and names.
func TestFinishedHomeIsCheckedForAViewerWithLimits(t *testing.T) {
	kid := frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
	film := func(id int64, rating string) core.Title {
		return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: fmt.Sprint("Film ", id), ContentRating: rating, Year: 2001, Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)}
	}
	franchise := core.CollectionKey(8092)
	type shelf struct {
		row    model.Hub
		source core.Hub
	}
	card := func(id int64) model.Metadata {
		return model.Metadata{RatingKey: core.MovieKey(id).String(), Title: fmt.Sprintf("Film %d.", id)}
	}
	plain := shelf{row: model.Hub{HubIdentifier: "a", Metadata: []model.Metadata{card(1), card(2)}}}
	because := shelf{row: model.Hub{HubIdentifier: "home.because." + core.MovieKey(9).String(), Title: "Because You Watched Film 9", Metadata: []model.Metadata{card(1)}}}
	written := shelf{row: model.Hub{HubIdentifier: "home.llm.dark-nights", Title: "Like Film 9", Metadata: []model.Metadata{card(1)}}}
	collected := shelf{row: model.Hub{HubIdentifier: "c", Title: "Fight Collection", Metadata: []model.Metadata{card(1)}}, source: core.Hub{ID: "c", Key: franchise}}
	airing := fixedNow.Add(-time.Hour)
	live := shelf{row: model.Hub{HubIdentifier: "live", Context: "hub.livetv.onnow", Metadata: []model.Metadata{
		{RatingKey: "channel-1", Title: "News", LiveChannel: "one", LiveStart: airing.Unix()}, {RatingKey: "channel-2", Title: "No guide", LiveChannel: "two"}}}}
	named := func(row model.Hub) shelf { return shelf{row: row, source: core.Hub{ID: "c", Key: franchise}} }
	nothing := func(map[core.RatingKey]core.Title, map[core.RatingKey]core.Collection) {}
	playlist := shelf{row: model.Hub{HubIdentifier: "home.playlists", Metadata: []model.Metadata{{RatingKey: core.PlaylistKey(1).String(), Type: "playlist", Title: "Mine"}}}}
	for _, tc := range []struct {
		name   string
		shelf  shelf
		change func(titles map[core.RatingKey]core.Title, cols map[core.RatingKey]core.Collection)
		stays  bool   // no new Home is waited for
		gone   string // what is not on it any more
	}{
		{"a title elsewhere", plain, func(titles map[core.RatingKey]core.Title, _ map[core.RatingKey]core.Collection) {
			titles[core.MovieKey(7)] = film(7, "R")
		}, true, ""},
		{"a title on it", plain, func(titles map[core.RatingKey]core.Title, _ map[core.RatingKey]core.Collection) {
			titles[core.MovieKey(2)] = film(2, "R")
		}, true, "Film 2."},
		{"a title on it is gone", plain, func(titles map[core.RatingKey]core.Title, _ map[core.RatingKey]core.Collection) {
			delete(titles, core.MovieKey(2))
		}, true, "Film 2."},
		{"beside a row named after a title", because, func(map[core.RatingKey]core.Title, map[core.RatingKey]core.Collection) {}, true, ""},
		{"the title a row is named after", because, func(titles map[core.RatingKey]core.Title, _ map[core.RatingKey]core.Collection) {
			titles[core.MovieKey(9)] = film(9, "R")
		}, true, "Because You Watched"},
		{"beside a name nobody can judge", written, func(map[core.RatingKey]core.Title, map[core.RatingKey]core.Collection) {}, false, ""},
		{"beside a collection", collected, func(map[core.RatingKey]core.Title, map[core.RatingKey]core.Collection) {}, true, ""},
		{"the collection has another name", collected, func(_ map[core.RatingKey]core.Title, cols map[core.RatingKey]core.Collection) {
			c := cols[franchise]
			c.Title = "Film 9 Collection"
			cols[franchise] = c
		}, true, "Fight Collection"},
		{"the collection is gone", collected, func(_ map[core.RatingKey]core.Title, cols map[core.RatingKey]core.Collection) {
			delete(cols, franchise)
		}, true, "Fight Collection"},
		{"beside Live TV", live, nothing, true, ""},
		{"on Live TV now: not theirs", live, nothing, true, "News"},
		{"on Live TV now: something else", live, nothing, true, "News"},
		{"on Live TV now: the channel is gone", live, nothing, true, "No guide"},
		{"on Live TV now: unread", live, nothing, true, "N"},
		{"a Live TV card without its channel", shelf{row: model.Hub{HubIdentifier: "live", Context: "hub.livetv.onnow", Metadata: []model.Metadata{{RatingKey: "channel-1", Title: "Film 9."}}}}, nothing, false, ""},
		{"an extra of a film", shelf{row: model.Hub{HubIdentifier: "x", Metadata: []model.Metadata{{RatingKey: "8000000000000005", Title: "Trailer of Film 9"}}}}, nothing, false, ""},
		{"a collection under the owner's own row name", named(model.Hub{HubIdentifier: "c", Title: "Friday fights", Metadata: []model.Metadata{card(1)}}), nothing, true, ""},
		{"a row named after two titles", shelf{row: model.Hub{HubIdentifier: "home.bridge." + core.MovieKey(1).String() + "." + core.MovieKey(9).String() + "@1", Title: "Where Film 1 Meets Film 9", Metadata: []model.Metadata{card(2)}}},
			func(titles map[core.RatingKey]core.Title, _ map[core.RatingKey]core.Collection) {
				titles[core.MovieKey(9)] = film(9, "R")
			}, true, "Where Film 1"},
		// Sixteen digits by chance in the token of a shelf are no title.
		{"beside a token in a link", shelf{row: model.Hub{HubIdentifier: "a", Key: "/hubs/home/a?etherShelf=af1000000000000077de1000000000000078&count=1000000000000079", Metadata: []model.Metadata{card(1)}}}, nothing, true, ""},
		{"beside a token in a path", shelf{row: model.Hub{HubIdentifier: "a", Key: "/hubs/shelf/af1000000000000077de/items", Metadata: []model.Metadata{card(1)}}}, nothing, true, ""},
		{"a row from their own playlist", shelf{row: model.Hub{HubIdentifier: "p", Title: "Friday", Metadata: []model.Metadata{card(1)}}, source: core.Hub{ID: "playlist.1", Key: core.PlaylistKey(1)}}, nothing, true, ""},
		{"beside their playlists", playlist, func(map[core.RatingKey]core.Title, map[core.RatingKey]core.Collection) {}, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rev, revMu := experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0"}, sync.Mutex{} // a refresh reads it too
			moved := func() {
				revMu.Lock()
				defer revMu.Unlock()
				rev.Policy++
				rev.MovieHubs.Visibility++
			}
			var catalog batchCatalog
			var cols *fakeCollections
			lineup := &onNowLineup{channels: []string{"one", "two"}, start: airing}
			f := newFixture(func(d *testServerDeps) {
				catalog = batchCatalog{d.Catalog.(*fakeCatalog), nil, nil}
				d.Catalog = catalog
				cols = d.Collections.(*fakeCollections)
				d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
					revMu.Lock()
					defer revMu.Unlock()
					return rev, nil
				}}
			})
			defer f.srv.Close()
			f.srv.setLiveTV(lineup)
			f.srv.setTestSubscription(true)
			for _, id := range []int64{1, 2, 7, 9} {
				catalog.titles[core.MovieKey(id)] = film(id, "G")
			}
			cols.cols[franchise] = core.Collection{Key: franchise, Title: "Fight Collection", Kind: "franchise", Type: core.TypeMovie, ChildCount: 1}
			builds, body := 0, ""
			get := func() int {
				ctx := withRequest(t.Context(), &Request{User: &kid, Format: model.JSON})
				w := httptest.NewRecorder()
				f.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
					if ctx.Value(homeRefreshKey{}) != nil || !wholeHome(ctx) {
						return homeBuild{mc: &model.MediaContainer{}, skipCache: true} // behind the answer, or a row alone
					}
					builds++
					row := tc.shelf.row
					row.Size = len(row.Metadata)
					hubs := []model.Hub{row}
					if row.HubIdentifier != "a" {
						hubs = append(hubs, plain.row)
					}
					return homeBuild{mc: &model.MediaContainer{Hub: hubs}, served: map[string]frontend.Hub{row.HubIdentifier: tc.shelf.source}}
				})
				if w.Code != http.StatusOK {
					t.Fatalf("%d: %s", w.Code, w.Body)
				}
				body = w.Body.String()
				return builds
			}
			for range 2 {
				if get() != 1 {
					t.Fatal("the first Home is not kept")
				}
			}
			first := body
			// A row named after a title they may not see is not on it at all.
			if tc.name == "the title a row is named after" {
				tc.change(catalog.titles, cols.cols)
				moved()
				ctx := withRequest(t.Context(), &Request{User: &kid, Format: model.JSON})
				w := httptest.NewRecorder()
				f.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?count=5", nil), "hubs/promoted", func(context.Context, *http.Request) homeBuild {
					return homeBuild{mc: &model.MediaContainer{Hub: []model.Hub{tc.shelf.row, plain.row}}}
				})
				if body := w.Body.String(); strings.Contains(body, "Because") || !strings.Contains(body, "Film 2.") {
					t.Errorf("%s", body)
				}
			}
			for want := 1; want <= 3; want++ {
				catalog.mu.Lock()
				tc.change(catalog.titles, cols.cols)
				catalog.mu.Unlock()
				moved()
				switch strings.TrimPrefix(tc.name, "on Live TV now: ") {
				case "not theirs":
					lineup.channels = []string{"two"}
				case "something else":
					lineup.start = airing.Add(time.Minute)
				case "the channel is gone":
					lineup.channels = []string{"one"}
				case "unread":
					lineup.err = errors.New("disk busy")
				}
				if got := get(); (got == 1) != tc.stays {
					t.Fatalf("after change %d: %d builds", want, got)
				}
				for _, on := range []string{tc.shelf.row.Title, "Film 1.", "Film 2.", "News", "No guide"} {
					there := strings.Contains(body, on) || !strings.Contains(first, on)
					if gone := tc.gone != "" && strings.Contains(on, tc.gone); there == gone {
						t.Errorf("after change %d, %q is there %t: %s", want, on, there, body)
					}
				}
			}
		})
	}
}

// A title that a viewer may not see any more, since their Home was begun, is not
// on it. The others are, and what is no title stays as it is.
func TestHomeLeavesOutWhatBecameForbiddenMeanwhile(t *testing.T) {
	kid := frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
	film := func(id int64, rating string) core.Title {
		return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: fmt.Sprint("Film ", id), ContentRating: rating, Year: 2001, Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)}
	}
	for _, change := range []string{"rating", "gone", "nothing"} {
		rev := experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0"}
		var catalog batchCatalog
		f := newFixture(func(d *testServerDeps) {
			catalog = batchCatalog{d.Catalog.(*fakeCatalog), map[core.RatingKey]core.Title{core.MovieKey(4): film(4, "G"), core.MovieKey(5): film(5, "R")}, nil}
			d.Catalog = catalog
			d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) { return rev, nil }}
		})
		for id := int64(1); id <= 3; id++ {
			catalog.titles[core.MovieKey(id)] = film(id, "G")
		}
		builds := 0
		ctx := withRequest(t.Context(), &Request{User: &kid, Format: model.JSON})
		w := httptest.NewRecorder()
		f.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil), "hubs/promoted", func(context.Context, *http.Request) homeBuild {
			builds++
			item := func(id int64) model.Metadata {
				return model.Metadata{RatingKey: core.MovieKey(id).String(), Title: fmt.Sprintf("Film %d.", id)}
			}
			mc := &model.MediaContainer{Size: 3, Hub: []model.Hub{
				{HubIdentifier: "a", Size: 2, TotalSize: model.Ptr(9), Metadata: []model.Metadata{item(1), item(2)}},
				{HubIdentifier: "b", Size: 1, Metadata: []model.Metadata{item(2)}},
				{HubIdentifier: "c", Size: 4, Metadata: []model.Metadata{{RatingKey: "a-playlist", Title: "Mine."}, item(3), item(4), item(5)}},
			}}
			// Film 2 changes after the rows were read.
			switch change {
			case "rating":
				catalog.titles[core.MovieKey(2)] = film(2, "R")
			case "gone":
				delete(catalog.titles, core.MovieKey(2))
			}
			rev.Policy++
			return homeBuild{mc: mc}
		})
		body := w.Body.String()
		if w.Code != http.StatusOK || builds != 1 || w.Header().Get("X-Ether-Home-Partial") != "" {
			t.Fatalf("%s: %d after %d builds, headers %v", change, w.Code, builds, w.Header())
		}
		if strings.Contains(body, "Film 2.") != (change == "nothing") || !strings.Contains(body, "Film 1.") || !strings.Contains(body, "Film 3.") || !strings.Contains(body, "Mine.") ||
			!strings.Contains(body, "Film 4.") || strings.Contains(body, "Film 5.") {
			t.Errorf("%s: %s", change, body)
		}
		if change != "nothing" && (strings.Contains(body, `"hubIdentifier":"b"`) || !strings.Contains(body, `"totalSize":8`)) {
			t.Errorf("%s: an empty row or a wrong total: %s", change, body)
		}
		f.srv.Close()
	}
}

// Under -race: the check of a finished Home works without the lock, while other
// requests write to the same entry and its refreshes come and go.
func TestFinishedHomeIsCheckedWhileOthersUseIt(t *testing.T) {
	kid := frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
	rev, mu := experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0"}, sync.Mutex{}
	f := newFixture(func(d *testServerDeps) {
		c := batchCatalog{d.Catalog.(*fakeCatalog), nil, nil}
		d.Catalog = c
		for _, id := range []int64{1, 2} {
			c.titles[core.MovieKey(id)] = core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: "Film", ContentRating: "G", Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)}
		}
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
			mu.Lock()
			defer mu.Unlock()
			return rev, nil
		}}
	})
	defer f.srv.Close()
	get := func() {
		ctx := withRequest(t.Context(), &Request{User: &kid, Format: model.JSON})
		w := httptest.NewRecorder()
		f.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil), "hubs/promoted", func(context.Context, *http.Request) homeBuild {
			return homeBuild{mc: &model.MediaContainer{Hub: []model.Hub{{HubIdentifier: "a", Size: 2, Metadata: []model.Metadata{{RatingKey: core.MovieKey(1).String(), Title: "F1"}, {RatingKey: core.MovieKey(2).String(), Title: "F2"}}}}}}
		})
		if w.Code != http.StatusOK {
			t.Errorf("%d", w.Code)
		}
	}
	get()
	for range 10 {
		mu.Lock()
		rev.Policy++
		mu.Unlock()
		var wg sync.WaitGroup
		wg.Go(func() { // a page that has not moved, or one that has: both write to the entry
			for range 20 {
				mu.Lock()
				rev.Policy++
				mu.Unlock()
				get()
			}
		})
		for range 8 {
			wg.Go(func() {
				for range 10 {
					get()
				}
			})
		}
		wg.Wait()
	}
}
