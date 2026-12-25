package plex

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/sessions"
)

type testHomeCache struct {
	Revision       func(context.Context, *frontend.User) (frontend.HomeRevision, error)
	NoProviderWait func(context.Context) context.Context
	Layout         func() uint64
	Config         func() uint64
	Catalog        func() uint64
}

type testServerDeps struct {
	Deps
	Experience          frontend.Experience
	HomeCache           *testHomeCache
	Catalog             frontend.Catalog
	Collections         frontend.Collections
	State               frontend.State
	Playlists           frontend.Playlists
	Recommender         frontend.Recommender
	VibeSearch          frontend.VibeSearcher
	Search              frontend.SearchSources
	FavoriteShowsFor    func(context.Context, *frontend.User, []frontend.RatingKey) (map[frontend.RatingKey]bool, error)
	FilterAvailable     func(context.Context, []frontend.Title) []frontend.Title
	JudgedOnFacts       func(context.Context) func(frontend.Title) bool
	PrioritizeAvailable func(context.Context, []frontend.Title) []frontend.Title
	EpisodeOrder        frontend.EpisodeOrder
	Discovery           *frontend.DiscoveryFeatures
	Dashboard           frontend.Dashboard
	Resources           frontend.ResourceStatistics
	LibraryTitles       func() (movies, shows string)
}

func hostOf[T any](d *T) *frontend.Host {
	if d == nil {
		return nil
	}
	switch v := any(d).(type) {
	case *Deps:
		return &v.Host
	case *testServerDeps:
		return &v.Deps.Host
	default:
		panic("unsupported deps pointer")
	}
}

func (d testServerDeps) experienceService() frontend.Experience {
	if d.Experience != nil {
		return d.Experience
	}
	var rev func(context.Context, *frontend.User) (frontend.HomeRevision, error)
	var noWait func(context.Context) context.Context
	if d.HomeCache != nil {
		rev = d.HomeCache.Revision
		noWait = d.HomeCache.NoProviderWait
	}
	return experience.NewDirectService(experience.ServiceDeps{
		Catalog:             d.Catalog,
		Collections:         d.Collections,
		State:               d.State,
		Playlists:           d.Playlists,
		Recommender:         d.Recommender,
		VibeSearch:          d.VibeSearch,
		SearchSources:       d.Search,
		FavoriteShowsFor:    d.FavoriteShowsFor,
		FilterAvailable:     d.FilterAvailable,
		JudgedOnFacts:       d.JudgedOnFacts,
		PrioritizeAvailable: d.PrioritizeAvailable,
		EpisodeOrder:        d.EpisodeOrder,
		Discovery:           d.Discovery,
		Dashboard:           d.Dashboard,
		Resources:           d.Resources,
		LibraryTitles:       d.LibraryTitles,
		HomeRevision:        rev,
		NoProviderWait:      noWait,
		Now:                 d.Deps.Host.Now,
	})
}

func (d testServerDeps) pageFreshnessFunc() func() frontend.PageFreshness {
	if d.HomeCache == nil {
		return nil
	}
	hc := d.HomeCache
	return func() frontend.PageFreshness {
		var f frontend.PageFreshness
		if hc.Layout != nil {
			f.Layout = hc.Layout()
		}
		if hc.Config != nil {
			f.Config = hc.Config()
		}
		if hc.Catalog != nil {
			f.Catalog = hc.Catalog()
		}
		return f
	}
}

// testStores returns the real sessions-backed store factory for tests.
func testStores() *sessions.LocalRuntime {
	return sessions.NewLocalRuntime(sessions.LocalRuntimeDeps{})
}

// testRuntime is the session runtime production hands to the Plex server: a
// real sessions.LocalRuntime with replaceable playback, transcoder and DB.
// Production wires NewServer(Deps{Host: host}) and reaches everything through
// host.Sessions; the fixture does the same, so a handler that reads raw
// s.d.Playback / s.d.Transcoder / s.d.DB fails here exactly as it would in
// production.
type testRuntime struct {
	*sessions.LocalRuntime
	playback   atomic.Value // core.Playback
	transcoder atomic.Value // core.Transcoder
	db         atomic.Value // *sql.DB
}

func newTestRuntime() *testRuntime {
	return &testRuntime{LocalRuntime: sessions.NewLocalRuntime(sessions.LocalRuntimeDeps{})}
}

func (r *testRuntime) setPlayback(p core.Playback) {
	if r == nil {
		return
	}
	r.playback.Store(&p)
}
func (r *testRuntime) setTranscoder(t core.Transcoder) {
	if r == nil {
		return
	}
	r.transcoder.Store(&t)
}
func (r *testRuntime) setDB(db *sql.DB) {
	if r == nil {
		return
	}
	r.db.Store(&db)
}

func (r *testRuntime) Playback() frontend.Playback {
	if p, ok := r.playback.Load().(*core.Playback); ok && p != nil && *p != nil {
		return *p
	}
	return r.LocalRuntime.Playback()
}
func (r *testRuntime) Transcoder() frontend.Transcoder {
	if t, ok := r.transcoder.Load().(*core.Transcoder); ok && t != nil && *t != nil {
		return *t
	}
	return r.LocalRuntime.Transcoder()
}
func (r *testRuntime) DB() *sql.DB {
	if db, ok := r.db.Load().(**sql.DB); ok && db != nil && *db != nil {
		return *db
	}
	return r.LocalRuntime.DB()
}

// currentPlayback and currentTranscoder return what the runtime holds without
// re-entering the broker, so fixture wrappers do not recurse through the
// surface that wraps them.
func (r *testRuntime) currentPlayback() core.Playback {
	if p, ok := r.playback.Load().(*core.Playback); ok && p != nil {
		return *p
	}
	return nil
}
func (r *testRuntime) currentTranscoder() core.Transcoder {
	if t, ok := r.transcoder.Load().(*core.Transcoder); ok && t != nil {
		return *t
	}
	return nil
}

func withTestEncoder(enc frontend.SegmentedEncoder) func(*testServerDeps) {
	return func(d *testServerDeps) {
		rt := newTestRuntime()
		rt.LocalRuntime = sessions.NewLocalRuntime(sessions.LocalRuntimeDeps{Encoder: enc})
		d.Host.Sessions = rt
	}
}

// testDeps fills the required host factories in d, leaving explicitly set
// fields alone. Playback, transcoder and DB live only on the session runtime,
// never on Deps, mirroring production wiring.
func testDeps(d Deps) Deps {
	if d.Host.Sessions == nil {
		d.Host.Sessions = newTestRuntime()
	}
	if d.Host.Experience == nil {
		d.Host.Experience = experience.NewDirectService(experience.ServiceDeps{Now: d.Host.Now})
	}
	if d.Host.TitleNames == nil {
		d.Host.TitleNames = &frontend.TitleNameSearch{
			Matcher: catalog.TitleNameMatcher,
			Ranker:  catalog.RankTitleNames,
			Leader:  catalog.TitleNameLeads,
		}
	}
	return d
}

func newTestServer(d testServerDeps) *Server {
	if d.Deps.Host.Sessions == nil {
		rt := newTestRuntime()
		rt.setPlayback(d.Playback)
		rt.setTranscoder(d.Transcoder)
		rt.setDB(d.DB)
		d.Deps.Host.Sessions = rt
	} else if rt, ok := d.Host.Sessions.(*testRuntime); ok {
		if d.Playback != nil {
			rt.setPlayback(d.Playback)
		}
		if d.Transcoder != nil {
			rt.setTranscoder(d.Transcoder)
		}
		if d.DB != nil {
			rt.setDB(d.DB)
		}
	} else if lr, ok := d.Host.Sessions.(*sessions.LocalRuntime); ok {
		lr.FillDefaults(sessions.LocalRuntimeDeps{
			Playback:   d.Playback,
			Transcoder: d.Transcoder,
			DB:         d.DB,
		})
	}
	if d.Deps.Host.Experience == nil {
		d.Deps.Host.Experience = d.experienceService()
	}
	if pf := d.pageFreshnessFunc(); pf != nil {
		d.Deps.Host.PageFreshness = pf
	}
	d.Deps = testDeps(d.Deps)
	server := NewServer(d.Deps)
	if d.HomeCache != nil {
		testHomeCaches.Store(weak.Make(server), d.HomeCache)
	}
	if client := d.Host.MetadataHTTP; client != nil {
		server.setImages(newFixtureArtworkCache(128<<20, client))
	}
	return server
}

// fixtureArtworkCache reads responses from the fixture client supplied by the
// test. Runtime artwork requests use the guarded cache created by NewServer.
type fixtureArtworkCache struct {
	*artworkservice.RemoteCache
	store  *artwork.Images
	client *http.Client
}

func newFixtureArtworkCache(budget int64, client *http.Client) *fixtureArtworkCache {
	store := artwork.NewImages(artwork.ImagesOptions{MemoryBytes: budget})
	return &fixtureArtworkCache{RemoteCache: artworkservice.NewBackedRemoteCache(store), store: store, client: client}
}

func (c *fixtureArtworkCache) Get(ctx context.Context, rawURL string, now time.Time) (*frontend.ArtworkRemoteImage, error) {
	data, ct, err := c.store.GetLoaded(ctx, rawURL, func(ctx context.Context) ([]byte, string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, "", err
		}
		resp, err := c.client.Do(req)
		if err != nil {
			return nil, "", err
		}
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusNotFound:
			return nil, "", artwork.ErrNotFound
		case http.StatusOK:
			data, err := io.ReadAll(io.LimitReader(resp.Body, artworkservice.MaxImageBytes))
			return data, resp.Header.Get("Content-Type"), err
		default:
			return nil, "", fmt.Errorf("fixture image status %d", resp.StatusCode)
		}
	})
	if err != nil {
		return nil, err
	}
	return &frontend.ArtworkRemoteImage{URL: rawURL, Data: data, ContentType: ct, FetchedAt: now}, nil
}

// setPlayback replaces the playback implementation the server sees through its
// session runtime, so the change is visible exactly where production reads it.
func (s *Server) setPlayback(p core.Playback) {
	if s == nil {
		return
	}
	if rt := s.testRuntime(); rt != nil {
		rt.setPlayback(p)
	}
}

// setTranscoder replaces the transcoder implementation through the runtime.
func (s *Server) setTranscoder(t core.Transcoder) {
	if s == nil {
		return
	}
	if rt := s.testRuntime(); rt != nil {
		rt.setTranscoder(t)
	}
}

// setDB replaces the durable store the server sees through the runtime.
func (s *Server) setDB(db *sql.DB) {
	if s == nil {
		return
	}
	if rt := s.testRuntime(); rt != nil {
		rt.setDB(db)
	}
}

// testRuntime returns the fixture session runtime from the bound host. It stays
// reachable there even after a broker mount swaps the runtime the server
// resolves its playback and transcoder through.
func (s *Server) testRuntime() *testRuntime {
	if s == nil {
		return nil
	}
	rt, _ := s.getHost().Sessions.(*testRuntime)
	return rt
}

// testHomeCaches keeps each fixture's home-cache hooks (revision, counters
// and NoProviderWait) across setters that rebind the experience service.
var testHomeCaches sync.Map // weak.Pointer[Server] -> *testHomeCache

func (s *Server) currentTestDeps() testServerDeps {
	if s == nil {
		return testServerDeps{}
	}
	deps := s.d
	deps.Host = s.getHost()
	deps.Host.Experience = nil
	var libTitles func() (string, string)
	if m, sh := s.exp().LibraryTitles(); m != "" || sh != "" {
		libTitles = func() (string, string) { return m, sh }
	}
	var homeCache *testHomeCache
	if v, ok := testHomeCaches.Load(weak.Make(s)); ok {
		homeCache = v.(*testHomeCache)
	}
	return testServerDeps{
		Deps:                deps,
		HomeCache:           homeCache,
		Catalog:             s.catalog(),
		Collections:         s.collections(),
		State:               s.state(),
		Playlists:           s.playlists(),
		Recommender:         s.recommender(),
		VibeSearch:          s.vibeSearch(),
		Search:              s.searchSources(),
		FavoriteShowsFor:    s.favoriteShowsFor(),
		FilterAvailable:     s.filterAvailable(),
		JudgedOnFacts:       s.judgedOnFacts(),
		PrioritizeAvailable: s.prioritizeAvailable(),
		EpisodeOrder:        s.episodeOrder(),
		Discovery:           s.discovery(),
		Dashboard:           s.dashboard(),
		Resources:           s.resources(),
		LibraryTitles:       libTitles,
	}
}

func (s *Server) updateTestDeps(fn func(*testServerDeps)) {
	d := s.currentTestDeps()
	fn(&d)
	s.bindHost(frontend.Host{
		Experience:    d.experienceService(),
		PageFreshness: d.pageFreshnessFunc(),
	})
}

func (s *Server) setCatalog(v frontend.Catalog) {
	s.updateTestDeps(func(d *testServerDeps) { d.Catalog = v })
}
func (s *Server) setCollections(v frontend.Collections) {
	s.updateTestDeps(func(d *testServerDeps) { d.Collections = v })
}
func (s *Server) setState(v frontend.State) {
	s.updateTestDeps(func(d *testServerDeps) { d.State = v })
}
func (s *Server) setRecommender(v frontend.Recommender) {
	s.updateTestDeps(func(d *testServerDeps) { d.Recommender = v })
}
func (s *Server) setFilterAvailable(v func(context.Context, []frontend.Title) []frontend.Title) {
	s.updateTestDeps(func(d *testServerDeps) { d.FilterAvailable = v })
}
func (s *Server) setEpisodeOrder(v frontend.EpisodeOrder) {
	s.updateTestDeps(func(d *testServerDeps) { d.EpisodeOrder = v })
}
func (s *Server) setDiscovery(v *frontend.DiscoveryFeatures) {
	s.updateTestDeps(func(d *testServerDeps) { d.Discovery = v })
}
func (s *Server) setDashboard(v frontend.Dashboard) {
	s.updateTestDeps(func(d *testServerDeps) { d.Dashboard = v })
}
func (s *Server) setResources(v frontend.ResourceStatistics) {
	s.updateTestDeps(func(d *testServerDeps) { d.Resources = v })
}
func (s *Server) setLibraryTitles(v func() (string, string)) {
	s.updateTestDeps(func(d *testServerDeps) { d.LibraryTitles = v })
}

func (s *Server) setImageURL(fn frontend.ImageURLFunc) {
	if fn == nil {
		fn = func(path, size string) string { return "https://image.tmdb.org/t/p/" + size + path }
	}
	s.mutateServices(func(svc *hostServices) { svc.imageURL = fn })
}

func (s *Server) setImages(cache frontend.ArtworkImageCache) {
	s.mutateServices(func(svc *hostServices) { svc.images = cache })
}

func (s *Server) setUltra(cache frontend.ArtworkPaletteCache) {
	s.mutateServices(func(svc *hostServices) { svc.ultra = cache })
}

func (s *Server) setGeneratedPosters(g frontend.TitlePosterRenderer) {
	s.mutateServices(func(svc *hostServices) { svc.generatedPosters = g })
}

func (s *Server) setLiveTV(ltv frontend.LiveTV) {
	s.mutateServices(func(svc *hostServices) { svc.liveTV = ltv })
}

func (s *Server) setSupport(rec frontend.DiagnosticRecorder) {
	s.mutateServices(func(svc *hostServices) { svc.support = rec })
}

func (s *Server) setClientSeen(fn func(string)) {
	s.mutateServices(func(svc *hostServices) { svc.clientSeen = fn })
}

func testServer(d Deps) *Server {
	d = testDeps(d)
	rt, _ := d.Host.Sessions.(frontend.SessionRuntime)
	return &Server{
		d:             d,
		host:          d.Host,
		runtime:       rt,
		streamRuntime: rt,
		experience:    d.Host.Experience,
		log:           slog.Default(),
	}
}

// updateTestDeps mutates the bound host services on a running server, keeping
// the session runtime that carries playback, transcoder and DB untouched.
func setDepsConfig[T any](d *T, fn func() config.Config) {
	h := hostOf(d)
	if h == nil {
		return
	}
	h.HostConfig = fn
	if fn == nil {
		h.Config = nil
		return
	}
	h.Config = func() frontend.Settings {
		return frontend.Settings{"serverName": fn().Server.FriendlyName}
	}
}

func depsConfig[T any](d *T) func() config.Config {
	h := hostOf(d)
	if h == nil {
		return nil
	}
	return h.HostConfig
}

func (s *Server) setTestConfig(fn func() config.Config) {
	s.mutateHost(func(h *frontend.Host) {
		h.HostConfig = fn
		if fn == nil {
			h.Config = nil
			return
		}
		h.Config = func() frontend.Settings {
			return frontend.Settings{"serverName": fn().Server.FriendlyName}
		}
	})
}

func (s *Server) testConfig() func() config.Config {
	if s == nil {
		return nil
	}
	return s.getHost().HostConfig
}

func setDepsNow[T any](d *T, fn func() time.Time) {
	if h := hostOf(d); h != nil {
		h.Now = fn
	}
}

func (s *Server) setTestNow(fn func() time.Time) {
	s.mutateHost(func(h *frontend.Host) { h.Now = fn })
}

func setDepsIdentity[T any](d *T, id Identity) {
	h := hostOf(d)
	if h == nil {
		return
	}
	if id.MachineIdentifier != "" {
		h.ServerIdentity.MachineID = id.MachineIdentifier
	}
	if id.FriendlyName != "" {
		h.ServerIdentity.FriendlyName = id.FriendlyName
	}
	if id.Version != "" {
		h.ServerIdentity.Version = id.Version
	}
	if id.Platform != "" {
		h.ServerIdentity.Platform = id.Platform
	}
	if id.PlatformVersion != "" {
		h.ServerIdentity.PlatformVersion = id.PlatformVersion
	}
	if id.MyPlexSubscription || len(id.OwnerFeatures) > 0 {
		sub, feats := id.MyPlexSubscription, append([]string(nil), id.OwnerFeatures...)
		h.OwnerSubscription = func() (bool, []string) { return sub, feats }
	}
}

func (s *Server) setTestSubscription(sub bool) {
	s.mutateHost(func(h *frontend.Host) {
		var feats []string
		if h.OwnerSubscription != nil {
			_, feats = h.OwnerSubscription()
		}
		h.OwnerSubscription = func() (bool, []string) { return sub, feats }
	})
}

func (s *Server) setTestPlatformVersion(v string) {
	s.mutateHost(func(h *frontend.Host) { h.ServerIdentity.PlatformVersion = v })
}

func setDepsOwnerSubscription[T any](d *T, fn func() (bool, []string)) {
	if h := hostOf(d); h != nil {
		h.OwnerSubscription = fn
	}
}

func (s *Server) setTestRepoFileURL(fn func(string) string) {
	s.mutateHost(func(h *frontend.Host) { h.RepoFileURL = fn })
}

func (s *Server) setTestPublicURL(fn func() string) {
	s.mutateHost(func(h *frontend.Host) { h.PublicOrigin = fn })
}

func setDepsAuth[T any](d *T, a core.Auth) {
	if h := hostOf(d); h != nil {
		h.Identity = frontend.BindAuth(a)
	}
}

func (s *Server) setTestAuth(a core.Auth) {
	s.mutateHost(func(h *frontend.Host) { h.Identity = frontend.BindAuth(a) })
}

func (s *Server) testAuth() *fakeAuth {
	if u, ok := s.getHost().Identity.(interface{ UnwrapAuth() core.Auth }); ok {
		fa, _ := u.UnwrapAuth().(*fakeAuth)
		return fa
	}
	return nil
}

func setDepsPolicy[T any](d *T, p frontend.ViewerPolicy) {
	if h := hostOf(d); h != nil {
		h.ViewerPolicy = wrapTestListingPolicy(p)
	}
}

func (s *Server) setTestPolicy(p frontend.ViewerPolicy) {
	s.mutateHost(func(h *frontend.Host) {
		h.ViewerPolicy = wrapTestListingPolicy(p)
	})
}

type testListingDefaults struct{}

func (testListingDefaults) BrowseBlocks(*frontend.User) ([]string, []string) { return nil, nil }
func (testListingDefaults) BrowseShareFilter(*frontend.User, frontend.MediaType) frontend.Filter {
	return frontend.Filter{}
}
func (testListingDefaults) BrowseExcludedKeys(context.Context, *frontend.User) ([]frontend.RatingKey, error) {
	return nil, nil
}

type testSafetyListingPolicy struct{ *safety.Service }

func (testSafetyListingPolicy) BrowseExcludedKeys(context.Context, *frontend.User) ([]frontend.RatingKey, error) {
	return nil, nil
}

type testListingPolicy struct {
	frontend.ViewerPolicy
	testListingDefaults
}

var (
	_ frontend.ListingPolicy = collectionGridPolicy{}
	_ frontend.ListingPolicy = keywordPolicy{}
	_ frontend.ListingPolicy = sharePolicy{}
	_ frontend.ListingPolicy = (*forwardedPolicy)(nil)
	_ frontend.ListingPolicy = (*attemptTestPolicy)(nil)
	_ frontend.ListingPolicy = blockAllKeyword("")
	_ frontend.ListingPolicy = unknownPolicy{}
	_ frontend.ListingPolicy = testReleaseChoicePolicy{}
	_ frontend.ListingPolicy = denyTitlePolicy{}
	_ frontend.ListingPolicy = discoveryHiddenPolicy{}
	_ frontend.ListingPolicy = viewerVideoOffPolicy{}
	_ frontend.ListingPolicy = testSafetyListingPolicy{}
	_ frontend.ListingPolicy = testListingPolicy{}
)

func wrapTestListingPolicy(p frontend.ViewerPolicy) frontend.ViewerPolicy {
	if p == nil {
		return nil
	}
	if _, ok := p.(frontend.ListingPolicy); ok {
		return p
	}
	if svc, ok := p.(*safety.Service); ok {
		if svc == nil {
			return nil
		}
		return testSafetyListingPolicy{Service: svc}
	}
	return testListingPolicy{ViewerPolicy: p}
}

func setDepsHTTPClient[T any](d *T, c *http.Client) {
	if h := hostOf(d); h != nil {
		h.MetadataHTTP = c
	}
}

func TestNewServerRequiresSessionStores(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("NewServer without SessionStores did not panic")
		}
	}()
	NewServer(Deps{})
}
