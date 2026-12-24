package mediabrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// countingLazy counts the static reads that reach the lazy broker: each is
// a source preparation (for a catalogue title, a source search and a debrid
// lookup) unless the broker already holds the file.
type countingLazy struct {
	lazyStub
	reads []frontend.PlanRequest
	at    []time.Time             // when each of reads arrived
	held  map[core.RatingKey]bool // titles whose source Ether already has
}

func (s *countingLazy) HoldsSource(_ context.Context, req frontend.PlanRequest) bool {
	return s.held[req.Item]
}

func (s *countingLazy) ServeAuthenticated(w http.ResponseWriter, _ *http.Request, _ string, req frontend.PlanRequest) {
	s.reads = append(s.reads, req)
	s.at = append(s.at, time.Now())
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write([]byte("abcdef"))
}

const infuseHeader = `MediaBrowser Client="Infuse-Direct", Device="Apple TV", DeviceId="infuse-device", Version="8.5.9", Token="account-secret"`

// probeTest mounts a frontend whose search answers with results.
type probeTest struct {
	inst    frontend.Instance
	lazy    *countingLazy
	results []core.RatingKey
}

func mountProbeTest(t *testing.T, front frontend.Frontend) *probeTest {
	t.Helper()
	viewer := &frontend.Viewer{ID: 1}
	p := &probeTest{lazy: &countingLazy{}}
	inst, err := front.Mount(context.Background(), frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		Sessions: frontendtest.Sessions{PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
			return frontend.PlayPlan{Estimated: true, DirectPlay: true}, nil
		}},
		Experience: frontendtest.Experience{SearchFunc: func(context.Context, *core.Viewer, core.Device, string, frontend.ItemQuery) (frontend.SearchPage, error) {
			var page core.Page
			for _, key := range p.results {
				typ := core.TypeMovie
				if key.Kind() == core.KindEpisode {
					typ = core.TypeEpisode
				}
				page.Items = append(page.Items, core.Title{Key: key, Type: typ, Title: "Result"})
			}
			page.Total = len(page.Items)
			return frontend.SearchPage{Page: page, TotalExact: true}, nil
		}},
		Capabilities: frontendtest.Capabilities{}, LazyStreams: p.lazy,
		SurfaceURL: func(context.Context, *http.Request) (string, error) { return "http://192.0.2.5:8096", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	p.inst = inst
	return p
}

// search answers path (a search) to header's device with keys as results.
func (p *probeTest) search(t *testing.T, path, header string, keys ...core.RatingKey) {
	t.Helper()
	p.results = keys
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("Authorization", header)
	w := httptest.NewRecorder()
	p.inst.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("search %s = %d %q", path, w.Code, w.Body.String())
	}
}

func staticRequest(method string, key core.RatingKey, header, query string) *http.Request {
	r := httptest.NewRequest(method, "/Videos/"+ids.RatingKeyGUID(key)+"/stream?Static=true&MediaSourceId="+ids.RatingKeyGUID(key)+query, nil)
	if header != "" {
		r.Header.Set("Authorization", header)
	}
	r.Header.Set("Range", "bytes=0-")
	return r
}

func staticRead(inst frontend.Instance, method string, key core.RatingKey, header, query string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, staticRequest(method, key, header, query))
	return w
}

// infuseSearch is the search Infuse sends for viewer 1.
var infuseSearch = func() string {
	user, err := ids.GUID(ids.User, 1)
	if err != nil {
		panic(err)
	}
	return "/Users/" + user + "/Items?searchTerm=matrix&IncludeItemTypes=Movie,Series,Episode&Recursive=true&Limit=24"
}()

// Infuse's search on 20 Dec 2026: it read the file of one result after
// another, with no PlaybackInfo, and prepared eighteen titles within seconds.
// Every such read is still served, but they prepare coldReadSpacing apart.
func TestProbeReadsAfterSearchAreSpacedOut(t *testing.T) {
	for _, front := range []frontend.Frontend{Jellyfin{MachineID: "test"}, Emby{MachineID: "test"}} {
		synctest.Test(t, func(t *testing.T) {
			p := mountProbeTest(t, front)
			defer p.inst.Close(context.Background())
			var keys []core.RatingKey
			for n := int64(1); n <= 18; n++ {
				key := core.MovieKey(555000 + n)
				if n%3 == 0 {
					key = core.EpisodeKey(1399, 1, int(n))
				}
				keys = append(keys, key)
			}
			p.search(t, infuseSearch, infuseHeader, keys[:9]...)
			p.search(t, "/Search/Hints?searchTerm=matrix", infuseHeader, keys[9:]...)
			start := time.Now()
			for n, key := range keys {
				p.play(t, key, infuseHeader, "GET")
				if at := p.lazy.at[n].Sub(start); at != time.Duration(n)*coldReadSpacing {
					t.Fatalf("%T: read %d prepared after %v", front, n, at)
				}
				time.Sleep(200 * time.Millisecond) // as logged between probes
			}
		})
	}
}

// An app that leaves the results while its read waits prepares nothing, and
// its next read of the title is served at once.
func TestProbeReadLeftWhileWaitingPreparesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := mountProbeTest(t, Jellyfin{MachineID: "test"})
		defer p.inst.Close(context.Background())
		p.search(t, infuseSearch, infuseHeader, core.MovieKey(631), core.MovieKey(632))
		p.play(t, core.MovieKey(631), infuseHeader, "GET")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		r := staticRequest("GET", core.MovieKey(632), infuseHeader, "").WithContext(ctx)
		p.inst.Handler().ServeHTTP(httptest.NewRecorder(), r)
		if len(p.lazy.reads) != 1 {
			t.Fatalf("an abandoned read prepared its title: %d broker reads", len(p.lazy.reads))
		}
		p.playAtOnce(t, core.MovieKey(632), infuseHeader, "GET")
	})
}

// Reads sent together wait no longer than reads sent one by one.
func TestColdReadWaitIsBounded(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	s := searchListings{now: func() time.Time { return now }}
	for n := range 18 {
		if wait := s.startCold(1, "device"); wait != min(time.Duration(n), 1)*coldReadSpacing {
			t.Fatalf("read %d waits %v", n, wait)
		}
	}
	if s.startCold(1, "other") != 0 || s.startCold(2, "device") != 0 {
		t.Fatal("another device or viewer waits")
	}
	now = now.Add(2 * coldReadSpacing)
	if wait := s.startCold(1, "device"); wait != 0 {
		t.Fatalf("a later read waits %v", wait)
	}
}

func (p *probeTest) playbackInfo(t *testing.T, key core.RatingKey, header string) {
	t.Helper()
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(key)+"/PlaybackInfo", strings.NewReader(`{"IsPlayback":false}`))
	r.Header.Set("Authorization", header)
	w := httptest.NewRecorder()
	p.inst.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo = %d %q", w.Code, w.Body.String())
	}
}

// play fails unless every read reaches the broker and returns its bytes.
func (p *probeTest) play(t *testing.T, key core.RatingKey, header string, methods ...string) {
	t.Helper()
	for _, method := range methods {
		before := len(p.lazy.reads)
		if w := staticRead(p.inst, method, key, header, ""); w.Code != http.StatusPartialContent || len(p.lazy.reads) != before+1 {
			t.Fatalf("play %s %d = %d %q, %d broker reads", method, key, w.Code, w.Body.String(), len(p.lazy.reads)-before)
		}
	}
}

// playAtOnce fails unless every read is also served without waiting. It runs
// in a synctest bubble, where only a wait moves the clock.
func (p *probeTest) playAtOnce(t *testing.T, key core.RatingKey, header string, methods ...string) {
	t.Helper()
	start := time.Now()
	p.play(t, key, header, methods...)
	if took := time.Since(start); took != 0 {
		t.Fatalf("play %d waited %v", key, took)
	}
}

// Search, then Play: the first read of the play is served, whatever came
// before it, and right after a probe it waits at most coldReadSpacing.
func TestPlayRightAfterSearchStartsFirstTime(t *testing.T) {
	played, probed := core.MovieKey(602), core.MovieKey(603)
	other := strings.Replace(infuseHeader, `DeviceId="infuse-device"`, `DeviceId="other-device"`, 1)
	for name, play := range map[string]func(*testing.T, *probeTest){
		// A direct cold read: no PlaybackInfo, no HEAD, no source yet.
		"GET alone": func(t *testing.T, p *probeTest) {
			p.playAtOnce(t, played, infuseHeader, "GET", "GET")
		},
		"GET alone right after a probe of another title": func(t *testing.T, p *probeTest) {
			p.play(t, probed, infuseHeader, "GET")
			start := time.Now()
			p.play(t, played, infuseHeader, "GET")
			if took := time.Since(start); took != coldReadSpacing {
				t.Fatalf("play waited %v", took)
			}
			p.playAtOnce(t, played, infuseHeader, "GET")
		},
		"GET alone some time after a probe": func(t *testing.T, p *probeTest) {
			p.play(t, probed, infuseHeader, "GET")
			time.Sleep(coldReadSpacing)
			p.playAtOnce(t, played, infuseHeader, "GET", "GET")
		},
		// The order of every captured Infuse play.
		"PlaybackInfo then GET": func(t *testing.T, p *probeTest) {
			p.play(t, probed, infuseHeader, "GET")
			p.playbackInfo(t, played, infuseHeader)
			p.playAtOnce(t, played, infuseHeader, "GET", "GET")
		},
		"HEAD then GET": func(t *testing.T, p *probeTest) {
			p.play(t, probed, infuseHeader, "GET")
			p.playAtOnce(t, played, infuseHeader, "HEAD", "GET", "GET")
		},
		"GET of a source Ether has": func(t *testing.T, p *probeTest) {
			p.lazy.held = map[core.RatingKey]bool{played: true}
			p.play(t, probed, infuseHeader, "GET")
			p.playAtOnce(t, played, infuseHeader, "GET", "GET")
		},
		"after its own probe": func(t *testing.T, p *probeTest) {
			p.play(t, probed, infuseHeader, "GET")
			p.play(t, played, infuseHeader, "GET")
			p.playAtOnce(t, played, infuseHeader, "GET", "GET")
		},
		"another device that did not search": func(t *testing.T, p *probeTest) {
			p.play(t, probed, infuseHeader, "GET")
			p.playAtOnce(t, played, other, "GET")
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := mountProbeTest(t, Jellyfin{MachineID: "test"})
				defer p.inst.Close(context.Background())
				p.search(t, infuseSearch, infuseHeader, played, probed)
				play(t, p)
			})
		})
	}
}

// A raw read's session ends after ten idle seconds, so a paused player has
// none. After a new search on the device its next seek still never waits.
func TestSeekAfterSearchDuringPlayIsServed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := mountProbeTest(t, Jellyfin{MachineID: "test"})
		defer p.inst.Close(context.Background())
		p.play(t, core.MovieKey(611), infuseHeader, "GET")
		time.Sleep(2 * time.Hour)
		p.search(t, infuseSearch, infuseHeader, core.MovieKey(611), core.MovieKey(612))
		p.play(t, core.MovieKey(612), infuseHeader, "GET")
		p.playAtOnce(t, core.MovieKey(611), infuseHeader, "GET", "GET")
	})
}

// A search that found the title but could not send its page lists nothing.
func TestFailedSearchLeavesPlaybackAlone(t *testing.T) {
	for _, path := range []string{infuseSearch, "/Search/Hints?searchTerm=matrix"} {
		for failAt := 1; failAt <= 2; failAt++ {
			p := mountProbeTest(t, Jellyfin{MachineID: "test"})
			p.results = []core.RatingKey{core.MovieKey(621)}
			calls := 0
			r := httptest.NewRequest("GET", path, nil)
			r = r.WithContext(frontend.WithCataloguePageAssembly(r.Context(), func() error {
				if calls++; calls >= failAt {
					return context.DeadlineExceeded
				}
				return nil
			}))
			r.Header.Set("Authorization", infuseHeader)
			w := httptest.NewRecorder()
			p.inst.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s failing at %d = %d, want 503", path, failAt, w.Code)
			}
			p.play(t, core.MovieKey(621), infuseHeader, "GET")
		}
	}
}

// Reads that never wait, even right after a cold read and a search that
// listed the item: a URL token alone (a player handed the link, as Jellyfin
// for Android TV and external players read it), Infuse's download client,
// and local files, which no debrid service prepares.
func TestOtherStaticReadsNeverWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := mountProbeTest(t, Jellyfin{MachineID: "test"})
		defer p.inst.Close(context.Background())
		download := strings.Replace(infuseHeader, `Client="Infuse-Direct"`, `Client="Infuse-Download"`, 1)
		p.search(t, infuseSearch, infuseHeader, core.MovieKey(603), core.MovieKey(604), core.RatingKey(5))
		p.search(t, infuseSearch, download, core.MovieKey(605))
		p.play(t, core.MovieKey(603), infuseHeader, "GET")
		start := time.Now()
		for n, w := range []*httptest.ResponseRecorder{
			staticRead(p.inst, "GET", core.MovieKey(604), "", "&api_key=account-secret&DeviceId=infuse-device"),
			staticRead(p.inst, "GET", core.MovieKey(605), download, ""),
			// The raw key the other static alias tests read is no catalogue title.
			staticRead(p.inst, "GET", core.RatingKey(5), infuseHeader, ""),
		} {
			if w.Code != http.StatusPartialContent {
				t.Fatalf("read %d = %d %q", n, w.Code, w.Body.String())
			}
		}
		if took := time.Since(start); took != 0 || len(p.lazy.reads) != 4 {
			t.Fatalf("reads waited %v, %d broker reads", took, len(p.lazy.reads))
		}
	})
}

func TestSearchListingsExpire(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	s := searchListings{now: func() time.Time { return now }, cap: 2}
	s.list(1, "device", []core.RatingKey{core.MovieKey(1)})
	if s.take(2, "device", core.MovieKey(1)) || s.take(1, "other", core.MovieKey(1)) || s.take(1, "device", core.MovieKey(2)) {
		t.Fatal("take matched the wrong listing")
	}
	if !s.take(1, "device", core.MovieKey(1)) || s.take(1, "device", core.MovieKey(1)) {
		t.Fatal("a listing answers one read")
	}
	s.open(1, "device", core.MovieKey(1))
	s.list(1, "device", []core.RatingKey{core.MovieKey(1)})
	if s.take(1, "device", core.MovieKey(1)) {
		t.Fatal("a search listed an opened title")
	}
	now = now.Add(openWindow)
	s.list(1, "device", []core.RatingKey{core.MovieKey(1)})
	now = now.Add(listedWindow)
	if s.take(1, "device", core.MovieKey(1)) {
		t.Fatal("listing outlived listedWindow")
	}
	s.list(1, "device", []core.RatingKey{core.MovieKey(2), core.MovieKey(3), core.MovieKey(4)})
	if s.take(1, "device", core.MovieKey(2)) || !s.take(1, "device", core.MovieKey(4)) {
		t.Fatal("searchListings holds more than its cap")
	}
}
