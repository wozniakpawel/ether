package catalog

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type gatedSeasonProvider struct {
	TMDB
	started, release chan struct{}
	calls            atomic.Int64
	err              error
}

func (p *gatedSeasonProvider) SeasonDetails(ctx context.Context, _ int64, season int) (*tmdb.SeasonDetails, error) {
	p.calls.Add(1)
	if season != 1 {
		return nil, core.ErrNotFound
	}
	select {
	case p.started <- struct{}{}:
	default:
	}
	select {
	case <-p.release:
		return nil, p.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestColdSeasonDiscoverySharesFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"provider failure", errors.New("provider unavailable")},
		{"publication deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			p := &gatedSeasonProvider{started: make(chan struct{}, 1), release: make(chan struct{}), err: tc.err}
			c, err := New(store.OpenTest(t), p, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(c.Close)
			release := sync.OnceFunc(func() { close(p.release) })
			t.Cleanup(release)

			const showID = 7331
			show := core.ShowKey(showID)
			ctx := t.Context()
			if err := c.UpsertDetailedTitle(ctx, core.Title{Key: show, Type: core.TypeShow,
				IDs: core.IDs{TMDB: showID}, Title: "Show", Released: now.AddDate(0, -1, 0),
			}); err != nil {
				t.Fatal(err)
			}
			seasons := []core.Title{
				{Key: core.SeasonKey(showID, 1), Type: core.TypeSeason, ShowKey: show, Season: 1, Title: "Season 1", Released: now.AddDate(0, -1, 0), ChildCount: 1},
				{Key: core.SeasonKey(showID, 2), Type: core.TypeSeason, ShowKey: show, Season: 2, Title: "Season 2", Released: now.AddDate(0, 1, 0), ChildCount: 1},
			}
			for _, season := range seasons {
				if err := c.UpsertTitle(ctx, season, false); err != nil {
					t.Fatal(err)
				}
			}
			if started, err := c.loadSeasonsLater(ctx, showID, nil); !started || err != nil {
				t.Fatalf("discovery admission = %v, %v", started, err)
			}
			<-p.started

			joined := make(chan struct{}, 2)
			results := make(chan error, 2)
			viewer := core.WithCompleteEpisodeList(ctx, show)
			viewer = core.WithColdPublicationWait(viewer, 3*time.Minute)
			viewer = core.WithPublicationWaitScope(viewer, func(wait func() error) error {
				joined <- struct{}{}
				return wait()
			})
			for range 2 {
				go func() {
					_, err := c.loadSeasons(viewer, showID, seasons[:1])
					results <- err
				}()
			}
			for range 2 {
				select {
				case <-joined:
				case err := <-results:
					t.Fatalf("reader returned before joining discovery: %v", err)
				}
			}
			release()
			for range 2 {
				if err := <-results; !errors.Is(err, tc.err) {
					t.Errorf("joined discovery = %v, want %v", err, tc.err)
				}
			}
			if started, err := c.loadSeasonsLater(ctx, showID, nil); started || !errors.Is(err, tc.err) {
				t.Errorf("discovery cooldown = %v, %v, want completed failure", started, err)
			}
			if _, err := c.loadSeasons(viewer, showID, seasons[:1]); !errors.Is(err, tc.err) {
				t.Errorf("cold open during cooldown = %v, want %v", err, tc.err)
			}
			if calls := p.calls.Load(); calls != 1 {
				t.Errorf("provider calls = %d, want one and no future-season call", calls)
			}
		})
	}
}

func TestColdOrderedShowWhenSeasonQueueIsFull(t *testing.T) {
	ctx := t.Context()
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.MetadataSources().Register(layoutSource{})
	order := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	c.SetEpisodeOrderDefault(func(context.Context, *core.Title) (EffectiveEpisodeOrder, error) {
		return EffectiveEpisodeOrder{LibraryDefault: order, LibraryID: 1}, nil
	})
	show := core.ShowKey(73)
	if err := c.UpsertDetailedTitle(ctx, core.Title{Key: show, Type: core.TypeShow,
		IDs: core.IDs{TMDB: 73, TVDB: 300}, Title: "Show", Released: metadataDate("2024-01-01"),
	}); err != nil {
		t.Fatal(err)
	}
	items, err := c.Children(ctx, show)
	if err != nil || len(items) != 1 || !items[0].SeasonSummaryOnly {
		t.Fatalf("cold order manifest = %+v, %v", items, err)
	}
	// Seed every occupied slot so admission stays saturated throughout the read.
	c.orderedSeasonLoads = map[orderFetchKey]*hydration{}
	for i := range seasonLoadLimit {
		c.orderedSeasonLoads[orderFetchKey{core.ShowKey(int64(80 + i)), order, -1}] = &hydration{done: make(chan struct{})}
	}
	ctx, pending := core.WithDetailPending(core.WithColdDetail(WithReadWaitBudget(ctx, 0), show), show)
	if items, err := c.Grandchildren(ctx, show); len(items) != 0 || !errors.Is(err, core.ErrNotAvailable) {
		t.Errorf("saturated ordered episodes = %+v, %v, want unavailable", items, err)
	}
	if fields := pending.Fields(); len(fields) != 0 {
		t.Errorf("unadmitted publication reported pending fields %v", fields)
	}
}

type gatedShowProvider struct {
	TMDB
	started, release chan struct{}
	err              error
}

func (p *gatedShowProvider) TVDetails(ctx context.Context, _ int64) (*tmdb.TVDetails, error) {
	p.started <- struct{}{}
	select {
	case <-p.release:
		return nil, p.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestColdSeasonOpenSharesSlowParentHydration(t *testing.T) {
	providerErr := errors.New("provider unavailable")
	p := &gatedShowProvider{started: make(chan struct{}, 1), release: make(chan struct{}), err: providerErr}
	c, err := New(store.OpenTest(t), p, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	release := sync.OnceFunc(func() { close(p.release) })
	t.Cleanup(release)
	ctx := t.Context()

	if _, err := c.getShow(WithReadWaitBudget(ctx, 0), 7331); !errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.ErrNotFound) {
		t.Fatalf("show read during hydration = %v, want unavailable", err)
	}
	<-p.started

	season := core.SeasonKey(7331, 1)
	cold := core.WithColdDetail(core.WithColdPublicationWait(ctx, 0), season)
	if _, err := c.Get(cold, season); !errors.Is(err, core.ErrDetailPending) || errors.Is(err, core.ErrNotFound) {
		t.Errorf("season read during parent hydration = %v, want pending", err)
	}

	release()
	c.WaitRefreshes()
	if _, err := c.Get(cold, season); !errors.Is(err, providerErr) || !errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.ErrNotFound) {
		t.Errorf("season read after parent failure = %v, want provider failure as unavailable", err)
	}
}

type undatedSeasonProvider struct {
	TMDB
	release chan struct{}
}

func (p *undatedSeasonProvider) SeasonDetails(ctx context.Context, _ int64, season int) (*tmdb.SeasonDetails, error) {
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &tmdb.SeasonDetails{SeasonNumber: season, Name: "Season 1", Episodes: []tmdb.Episode{
		{SeasonNumber: season, EpisodeNumber: 1, Name: "Pilot", AirDate: "2021-10-29"},
	}}, nil
}

// A season without a date can't be listed before its episodes are known. Until
// then a series page must say that its seasons are still loading, or an app
// keeps the empty list.
func TestColdShowReportsSeasonsItCannotListYet(t *testing.T) {
	ctx := t.Context()
	p := &undatedSeasonProvider{release: make(chan struct{})}
	c, err := New(store.OpenTest(t), p, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	release := sync.OnceFunc(func() { close(p.release) })
	t.Cleanup(release)
	const showID = 95
	show := core.ShowKey(showID)
	if err := c.UpsertDetailedTitle(ctx, core.Title{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: showID}, Title: "Swagger", Released: metadataDate("2021-10-29"), ChildCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertTitle(ctx, core.Title{Key: core.SeasonKey(showID, 1), Type: core.TypeSeason, ShowKey: show, Season: 1, Title: "Season 1", ChildCount: 1}, false); err != nil {
		t.Fatal(err)
	}
	open := func() (int, []string) {
		t.Helper()
		ctx, pending := core.WithDetailPending(core.WithColdDetail(WithReadWaitBudget(ctx, 0), show), show)
		items, err := c.Children(ctx, show)
		if err != nil {
			t.Fatal(err)
		}
		return len(items), pending.Fields()
	}
	if n, fields := open(); n != 0 || !slices.Contains(fields, "seasons") {
		t.Fatalf("first opening: %d seasons, pending %v", n, fields)
	}
	// Other series can hold every place for loading.
	c.hydrateMu.Lock()
	job := c.seasonLoading[showID]
	delete(c.seasonLoading, showID)
	for i := range seasonLoadLimit {
		c.seasonLoading[int64(1+i)] = &hydration{done: make(chan struct{})}
	}
	c.hydrateMu.Unlock()
	if n, fields := open(); n != 0 || !slices.Contains(fields, "seasons") {
		t.Errorf("behind other series: %d seasons, pending %v", n, fields)
	}
	c.hydrateMu.Lock()
	for i := range seasonLoadLimit {
		delete(c.seasonLoading, int64(1+i))
	}
	c.seasonLoading[showID] = job
	c.hydrateMu.Unlock()
	release()
	c.WaitRefreshes()
	if n, fields := open(); n != 1 || len(fields) != 0 {
		t.Errorf("once loaded: %d seasons, pending %v", n, fields)
	}
}

// emptySeriesProvider knows a series with one season of two episodes. It
// leaves them out of as many answers as empty says.
type emptySeriesProvider struct {
	TMDB
	empty          int64
	bare           bool // ... or names the season without an episode
	shows, seasons atomic.Int64
}

func (p *emptySeriesProvider) TVDetails(_ context.Context, id int64) (*tmdb.TVDetails, error) {
	d := &tmdb.TVDetails{TVShow: tmdb.TVShow{ID: id, Name: "Swagger", FirstAirDate: "2021-10-29"}, Status: "Ended"}
	if p.shows.Add(1) > p.empty {
		d.Seasons = []tmdb.SeasonSummary{{ID: 1, SeasonNumber: 1, Name: "Season 1", AirDate: "2021-10-29", EpisodeCount: 2}}
	} else if p.bare {
		d.Seasons = []tmdb.SeasonSummary{{ID: 1, SeasonNumber: 1, Name: "Season 1", AirDate: "2021-10-29"}}
	}
	return d, nil
}

func (p *emptySeriesProvider) SeasonDetails(_ context.Context, _ int64, season int) (*tmdb.SeasonDetails, error) {
	d := &tmdb.SeasonDetails{ID: 1, SeasonNumber: season, Name: "Season 1", AirDate: "2021-10-29"}
	if p.seasons.Add(1) > p.empty {
		for e := range 2 {
			d.Episodes = append(d.Episodes, tmdb.Episode{ID: int64(10 + e), SeasonNumber: season, EpisodeNumber: e + 1, Name: "Part", AirDate: "2021-10-29"})
		}
	}
	return d, nil
}

type addonSeries struct{}

func (addonSeries) ResolveMetadata(context.Context, core.MetadataRequest) (*core.Title, error) {
	return &core.Title{Type: core.TypeShow, IDs: core.IDs{TMDB: 95}, Title: "Swagger", Released: metadataDate("2021-10-29")}, nil
}

// A series can be stored without its seasons: by an add-on's list, by a server
// that ran an older release, or because TMDB left them out. Opening it asks for
// them, by every kind of read, and never takes the empty list for good.
func TestOpenedSeriesWithoutSeasonsIsLoadedAgain(t *testing.T) {
	const showID = 95
	show := core.ShowKey(showID)
	season := core.SeasonKey(showID, 1)
	series := core.Title{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: showID}, Title: "Swagger", Released: metadataDate("2021-10-29")}
	for _, tc := range []struct {
		name  string
		open  core.RatingKey
		empty int64
		store func(*testing.T, *Catalog)
	}{
		{"add-on list", show, 0, func(t *testing.T, c *Catalog) {
			c.RegisterMetadataProvider("addon", addonSeries{})
			if _, err := c.MaterializeMetadata(t.Context(), "addon", core.MetadataRequest{ID: "tt1", Type: core.TypeShow}); err != nil {
				t.Fatal(err)
			}
		}},
		{"stored as complete", show, 0, func(t *testing.T, c *Catalog) {
			if err := c.UpsertDetailedTitle(t.Context(), series); err != nil {
				t.Fatal(err)
			}
		}},
		{"TMDB left them out once", show, 1, func(t *testing.T, c *Catalog) {
			if err := c.UpsertTitle(t.Context(), series, true); err != nil {
				t.Fatal(err)
			}
		}},
		{"its season has no episodes", show, 0, func(t *testing.T, c *Catalog) {
			if err := c.UpsertDetailedTitle(t.Context(), series); err != nil {
				t.Fatal(err)
			}
			if err := c.UpsertDetailedTitle(t.Context(), core.Title{Key: season, Type: core.TypeSeason, ShowKey: show, Season: 1, Title: "Season 1", Released: metadataDate("2021-10-29")}); err != nil {
				t.Fatal(err)
			}
		}},
		{"season whose episodes never came", season, 0, func(t *testing.T, c *Catalog) {
			if err := c.UpsertDetailedTitle(t.Context(), series); err != nil {
				t.Fatal(err)
			}
			if err := c.UpsertDetailedTitle(t.Context(), core.Title{Key: season, Type: core.TypeSeason, ShowKey: show, Season: 1, Title: "Season 1", Released: metadataDate("2021-10-29"), ChildCount: 2}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		for _, cold := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, title page %t", tc.name, cold), func(t *testing.T) {
				p := &emptySeriesProvider{empty: tc.empty}
				c, err := New(store.OpenTest(t), p, config.Catalog{TMDBKey: "k"}, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(c.Close)
				tc.store(t, c)
				open := func() int {
					ctx := t.Context()
					if cold {
						ctx = core.WithColdDetail(ctx, tc.open)
					}
					items, err := c.Children(ctx, tc.open)
					if err != nil && !errors.Is(err, core.ErrDetailPending) {
						t.Fatal(err)
					}
					c.WaitRefreshes()
					return len(items)
				}
				open()
				want := 1
				if tc.open == season {
					want = 2
				}
				if n := open(); n != want {
					t.Errorf("second opening has %d rows, want %d (asked for the series %d times, for the season %d)", n, want, p.shows.Load(), p.seasons.Load())
				}
			})
		}
	}
}

// A series that has no seasons is asked for once in a while, not at every
// opening, and never while nobody opens it.
func TestOpenedSeriesThatHasNoSeasonsIsLeftAlone(t *testing.T) {
	for _, bare := range []bool{false, true} {
		t.Run(fmt.Sprintf("names a season %t", bare), func(t *testing.T) {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			p := &emptySeriesProvider{empty: 1000, bare: bare}
			c, err := New(store.OpenTest(t), p, config.Catalog{TMDBKey: "k"}, nil, WithNow(func() time.Time { return now }))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(c.Close)
			show := core.ShowKey(95)
			if err := c.UpsertDetailedTitle(t.Context(), core.Title{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: 95}, Title: "Swagger", Released: metadataDate("2021-10-29")}); err != nil {
				t.Fatal(err)
			}
			for range 5 {
				if items, err := c.Children(t.Context(), show); err != nil || len(items) > 1 {
					t.Fatal(items, err)
				}
				c.WaitRefreshes()
			}
			if n := p.shows.Load(); n != 1 {
				t.Errorf("asked %d times for five openings", n)
			}
			now = now.Add(emptyReloadPause + time.Second)
			if _, err := c.Children(t.Context(), show); err != nil {
				t.Fatal(err)
			}
			c.WaitRefreshes()
			if n := p.shows.Load(); n != 2 {
				t.Errorf("asked %d times after the pause, want 2", n)
			}
		})
	}
}

type bareFilmProvider struct {
	TMDB
	empty bool
	asked atomic.Int64
}

func (p *bareFilmProvider) MovieDetails(_ context.Context, id int64) (*tmdb.MovieDetails, error) {
	p.asked.Add(1)
	d := &tmdb.MovieDetails{Movie: tmdb.Movie{ID: id, Title: "Film", ReleaseDate: "2001-01-01"}}
	if !p.empty {
		d.Runtime = 100
	}
	return d, nil
}

// An earlier release stored an add-on's film as complete. Its page asks TMDB
// for the rest, once an hour if there is none.
func TestOpenedFilmWithoutDetailsIsLoadedAgain(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("TMDB has none %t", empty), func(t *testing.T) {
			now := time.Now()
			p := &bareFilmProvider{empty: empty}
			c, err := New(store.OpenTest(t), p, config.Catalog{TMDBKey: "k"}, nil, WithNow(func() time.Time { return now }))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(c.Close)
			key := core.MovieKey(7)
			if err := c.UpsertDetailedTitle(t.Context(), core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: 7}, Title: "Film", Released: metadataDate("2001-01-01")}); err != nil {
				t.Fatal(err)
			}
			now = now.Add(24 * time.Hour)
			// get, because Get also looks up a film's missing year.
			if _, err := c.get(t.Context(), key); err != nil || p.asked.Load() != 0 {
				t.Fatal("a read that is no title page asked TMDB", err)
			}
			for range 3 {
				film, err := c.get(core.WithColdDetail(t.Context(), key), key)
				if err != nil {
					t.Fatal(err)
				}
				if !empty && film.Runtime != 100*time.Minute {
					t.Errorf("runtime %s", film.Runtime)
				}
			}
			if n := p.asked.Load(); n != 1 {
				t.Errorf("asked %d times for three openings", n)
			}
		})
	}
}

// A background transaction can hold SQLite's writer for longer than a plain
// writer waits. What somebody opens for the first time keeps its place, so the
// page does not stay empty for the time a failed load is remembered.
func TestFirstOpeningOutlastsALongWriter(t *testing.T) {
	db, err := store.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	p := &emptySeriesProvider{}
	c, err := New(db, p, config.Catalog{TMDBKey: "k"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE long_writer(x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	holder, err := db.BeginTx(store.WithSQLiteBackgroundWriter(t.Context()), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err := holder.ExecContext(t.Context(), `INSERT INTO long_writer VALUES(1)`); err != nil {
		t.Fatal(err)
	}
	defer store.LimitWriterWait(t.Context(), db, 20*time.Millisecond)()

	show := core.ShowKey(95)
	open := func() (int, error) {
		items, err := c.Children(core.WithColdDetail(WithReadWaitBudget(t.Context(), 0), show), show)
		if errors.Is(err, core.ErrDetailPending) || errors.Is(err, core.ErrNotFound) {
			err = nil
		}
		return len(items), err
	}
	for p.shows.Load() == 0 {
		if _, err := open(); err != nil {
			t.Fatal(err)
		}
		runtime.Gosched()
	}
	// Plain writers that come later give up, so the first load has waited
	// longer than one of them may.
	for range 5 {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO long_writer VALUES(2)`); !store.IsWriteContention(err) {
			t.Fatalf("a plain writer got %v", err)
		}
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	c.WaitRefreshes()
	if _, err := open(); err != nil {
		t.Fatal(err)
	}
	c.WaitRefreshes()
	if n, err := open(); err != nil || n != 1 {
		t.Errorf("%d seasons after the long writer, %v", n, err)
	}
}

// heldSeriesProvider answers for the seasons of a series only once its gate
// is open.
type heldSeriesProvider struct {
	TMDB
	gates map[int64]chan struct{}
	asked chan int64
}

func (p *heldSeriesProvider) TVDetails(_ context.Context, id int64) (*tmdb.TVDetails, error) {
	return &tmdb.TVDetails{TVShow: tmdb.TVShow{ID: id, Name: "Series", FirstAirDate: "2021-10-29"}, Status: "Ended",
		Seasons: []tmdb.SeasonSummary{{ID: id, SeasonNumber: 1, Name: "Season 1", AirDate: "2021-10-29", EpisodeCount: 2}}}, nil
}

func (p *heldSeriesProvider) SeasonDetails(ctx context.Context, id int64, season int) (*tmdb.SeasonDetails, error) {
	p.asked <- id
	if gate := p.gates[id]; gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	d := &tmdb.SeasonDetails{ID: id, SeasonNumber: season, Name: "Season 1", AirDate: "2021-10-29"}
	for e := range 2 {
		d.Episodes = append(d.Episodes, tmdb.Episode{ID: id*10 + int64(e), SeasonNumber: season, EpisodeNumber: e + 1, Name: "Part", AirDate: "2021-10-29"})
	}
	return d, nil
}

// Two series load their episodes. Whoever opens a third one is not refused: it
// waits in line and loads without being asked for again. A read that is no
// opened page starts nothing.
func TestThirdOpenedSeriesWaitsForItsPlace(t *testing.T) {
	gate := make(chan struct{})
	p := &heldSeriesProvider{gates: map[int64]chan struct{}{1: gate, 2: gate}, asked: make(chan int64, 16)}
	c, err := New(store.OpenTest(t), p, config.Catalog{TMDBKey: "k"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	open := func(id int64, opened bool) (episodes int, pending bool, err error) {
		show := core.ShowKey(id)
		ctx := WithReadWaitBudget(t.Context(), 0)
		if opened {
			ctx = core.WithColdDetail(ctx, show)
		}
		ctx, fields := core.WithDetailPending(ctx, show)
		if _, err := c.Get(ctx, show); err != nil {
			return 0, false, err
		}
		if _, err := c.Children(ctx, show); err != nil {
			return 0, false, err
		}
		items, err := c.Grandchildren(ctx, show)
		return len(items), len(fields.Fields()) != 0 || errors.Is(err, core.ErrDetailPending), err
	}
	for id := int64(1); id <= 2; id++ {
		if _, _, err := open(id, true); errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("series %d: %v", id, err)
		}
		if got := <-p.asked; got != id {
			t.Fatalf("series %d was asked for, want %d", got, id)
		}
	}
	if _, pending, err := open(3, true); errors.Is(err, core.ErrNotAvailable) || !pending {
		t.Fatalf("a third series was refused: pending %v, %v", pending, err)
	}
	if err := c.UpsertDetailedTitle(t.Context(), core.Title{Key: core.ShowKey(4), Type: core.TypeShow, IDs: core.IDs{TMDB: 4}, Title: "Series", ChildCount: 1, Released: metadataDate("2021-10-29")}); err != nil {
		t.Fatal(err)
	}
	c.loadSeasonsLater(t.Context(), 4, nil)
	c.hydrateMu.Lock()
	third, listed := c.seasonLoading[3], c.seasonLoading[4]
	c.hydrateMu.Unlock()
	if third == nil || listed != nil {
		t.Fatalf("waiting: the opened series %v, the listed one %v", third != nil, listed != nil)
	}
	close(gate)
	<-third.done
	c.WaitRefreshes()
	if n, pending, err := open(3, true); n != 2 || pending || err != nil {
		t.Errorf("third series: %d episodes, pending %v, %v", n, pending, err)
	}
	if c.seasonPlaces != 0 {
		t.Errorf("%d places are still taken", c.seasonPlaces)
	}
}
