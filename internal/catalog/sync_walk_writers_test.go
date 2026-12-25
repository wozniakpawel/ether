package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/dburl"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// syncWalkFixtureEnv names a catalogue the walk test syncs into instead of
// the small one it seeds itself: a PostgreSQL URL or a SQLite data
// directory, built by seedReporterCatalogue at some scale (1× is the shape
// of the #1752 reporter's catalogue). The test writes into it, so point it
// at a copy.
const syncWalkFixtureEnv = "ETHER_SYNC_WALK_FIXTURE"

// reporterShape is the catalogue of the #1752 report: 23,251 movies,
// 7,835 shows, 92,019 episodes and 88,097 matched local files (half
// movies, half episodes), every file with a published release.
type reporterShape struct{ movies, shows, episodes, files int }

func reporterCatalogue(num, den int) reporterShape {
	return reporterShape{23251 * num / den, 7835 * num / den, 92019 * num / den, 88097 * num / den}
}

// seedReporterCatalogue bulk-loads the shape. PostgreSQL loads it with the
// catalogue triggers off (session_replication_role), as a restore does:
// only the base rows matter to the write costs the walk measures.
func seedReporterCatalogue(ctx context.Context, db *sql.DB, shape reporterShape) error {
	d := store.DialectOf(db)
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	perShow := max(shape.episodes/max(shape.shows, 1), 1)
	mBase, sBase, eBase := int64(core.MovieKey(0)), int64(core.ShowKey(0)), int64(core.EpisodeKey(0, 0, 0))
	series := func(n int) string {
		if d == store.Postgres {
			return fmt.Sprintf("generate_series(CAST(1 AS BIGINT),%d) AS g(i)", n)
		}
		return fmt.Sprintf("(WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<%d) SELECT i FROM c) g", n)
	}
	now := time.Now().Unix()
	var stmts []string
	if d == store.Postgres {
		stmts = append(stmts, `SET session_replication_role = replica`)
	}
	stmts = append(stmts,
		fmt.Sprintf(`INSERT INTO libraries(id,key,name,source,created_at,updated_at) VALUES(900001,'walkfixture','Fixture','local',%d,%d)`, now, now),
		fmt.Sprintf(`INSERT INTO local_roots(id,library_id,path,created_at,updated_at) VALUES(900001,900001,'/fixture',%d,%d)`, now, now),
		fmt.Sprintf(`INSERT INTO catalog_titles(key,type,title,sort_title,tmdb_id,imdb,year,released_ts,browsable,popularity,vote_count,rating)
			SELECT %d+i,'movie','Fixture Movie '||i,'fixture movie '||i,i,'tt'||(1000000+i),1990+(i%%35),631152000+(i%%12000)*86400,1,(i%%1000)*0.1,i%%5000,5.5 FROM %s`, mBase, series(shape.movies)),
		fmt.Sprintf(`INSERT INTO catalog_titles(key,type,title,sort_title,tmdb_id,imdb,tvdb,year,released_ts,browsable,popularity,vote_count,rating)
			SELECT %d+i,'show','Fixture Show '||i,'fixture show '||i,i,'tt'||(5000000+i),i,1990+(i%%35),631152000+(i%%12000)*86400,1,(i%%1000)*0.1,i%%5000,6.5 FROM %s`, sBase, series(shape.shows)),
		fmt.Sprintf(`INSERT INTO catalog_titles(key,type,title,tmdb_id,show_key,season,episode,year,released_ts,browsable)
			SELECT %d+((i-1)/%d+1)*10000000+10000+((i-1)%%%d+1),'episode','Episode '||i,0,%d+((i-1)/%d+1),1,(i-1)%%%d+1,2000,946684800,0 FROM %s`,
			eBase, perShow, perShow, sBase, perShow, perShow, series(shape.shows*perShow)),
		fmt.Sprintf(`INSERT INTO local_files(id,root_id,relpath,dir,created_at,updated_at,match_state,match_kind,kind,title_key,tmdb,imdb)
			SELECT i,900001,'m/'||i||'.mkv','m',%d,%d,'matched','movie',1,%d+((i-1)%%%d+1),(i-1)%%%d+1,'tt'||(1000000+(i-1)%%%d+1) FROM %s`,
			now, now, mBase, shape.movies, shape.movies, shape.movies, series(shape.files/2)),
		fmt.Sprintf(`INSERT INTO local_files(id,root_id,relpath,dir,created_at,updated_at,match_state,match_kind,kind,title_key,tmdb,tvdb)
			SELECT %d+i,900001,'e/'||i||'.mkv','e',%d,%d,'matched','episode',1,%d+((i-1)%%%d+1),(i-1)%%%d+1,(i-1)%%%d+1 FROM %s`,
			shape.files, now, now, sBase, shape.shows, shape.shows, shape.shows, series(shape.files/2)),
		fmt.Sprintf(`INSERT INTO local_file_episodes(file_id,season,episode) SELECT %d+i,1,((i-1)/%d)%%%d+1 FROM %s`, shape.files, shape.shows, perShow, series(shape.files/2)),
		`INSERT INTO local_file_plex_releases(file_id,release_id) SELECT id,'rel-'||id FROM local_files WHERE root_id=900001`,
	)
	if d == store.Postgres {
		stmts = append(stmts, `SET session_replication_role = origin`)
	}
	stmts = append(stmts, `ANALYZE`)
	for _, q := range stmts {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("seed %.60s: %w", q, err)
		}
	}
	return nil
}

// TestBuildSyncWalkFixture builds the reporter-shaped catalogue at
// ETHER_SYNC_WALK_SCALE (default 1) into the database syncWalkFixtureEnv
// names, for TestVoteWalkBesideCatalogueWriters and EXPLAIN runs.
func TestBuildSyncWalkFixture(t *testing.T) {
	db := openSyncWalkFixture(t, os.Getenv("ETHER_SYNC_WALK_BUILD"))
	scale, _ := strconv.Atoi(os.Getenv("ETHER_SYNC_WALK_SCALE"))
	if err := seedReporterCatalogue(t.Context(), db, reporterCatalogue(max(scale, 1), 1)); err != nil {
		t.Fatal(err)
	}
}

func openSyncWalkFixture(t *testing.T, target string) *sql.DB {
	t.Helper()
	if target == "" {
		t.Skip("no fixture named")
	}
	o := store.Options{URL: target}
	if !dburl.IsPostgres(target) {
		o = store.Options{Driver: "sqlite", DataDir: target}
	}
	db, _, err := store.OpenWith(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// walkTMDB serves a vote-sorted /discover walk of pages×20 movies over
// one date range. Every other movie is stored already (an update of its
// votes and popularity), the rest are new to the catalogue.
type walkTMDB struct {
	TMDB
	pages  int
	stored int64 // movies the fixture holds (tmdb ids 1..stored)
}

const walkNewIDs = 50_000_000

func (f *walkTMDB) Genres(context.Context, string) ([]tmdb.Genre, error) {
	return []tmdb.Genre{{ID: 18, Name: "Drama"}, {ID: 28, Name: "Action"}, {ID: 29, Name: "Genre 1"}, {ID: 30, Name: "Genre 2"}}, nil
}

func (f *walkTMDB) DiscoverMovies(_ context.Context, p tmdb.DiscoverParams) (*tmdb.Paged[tmdb.Movie], error) {
	page := &tmdb.Paged[tmdb.Movie]{Page: p.Page, TotalPages: f.pages, TotalResults: f.pages * 20}
	if p.Page > f.pages {
		return page, nil
	}
	for i := range 20 {
		n := int64((p.Page-1)*20 + i)
		id := walkNewIDs + n
		if n%2 == 0 && f.stored > 0 {
			id = 1 + (n*7919)%f.stored
		}
		page.Results = append(page.Results, tmdb.Movie{ID: id, Title: fmt.Sprintf("Walk Starlight %d", id),
			ReleaseDate: "2015-05-01", VoteCount: 5000 - int(n%4000), VoteAverage: 6.1, Popularity: 40 + float64(n%17),
			GenreIDs: []int{18, 28 + int(n%3)}, OriginalLanguage: "en"})
	}
	return page, nil
}

// #1752 and #1729: a catalogue sync on PostgreSQL never finished. Each
// title it inserted ran a local Parts trigger that read every local file
// match (260 ms a row on the reporter's catalogue), so a 64-title chunk
// stayed open for seconds; at REPEATABLE READ it then failed at COMMIT
// with 40001 whenever another catalogue writer had committed meanwhile,
// and the retry's 10 s budget cut the next attempt mid-upsert. Here a
// vote walk runs to the end while a local scan, a detail refresh of the
// same titles, the counter folds and the popularity rank rebuild and
// index swap write beside it. Every write commits without a retry, the
// walk's resume point is saved with every batch, and the walk's
// statements per stored title are a constant that does not grow with the
// catalogue (run at 1× and 10× with syncWalkFixtureEnv).
func TestVoteWalkBesideCatalogueWriters(t *testing.T) {
	var db *sql.DB
	stored := int64(0)
	pages := 40
	if target := os.Getenv(syncWalkFixtureEnv); target != "" {
		db = openSyncWalkFixture(t, target)
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM catalog_titles WHERE type='movie' AND key<?`, int64(core.MovieKey(walkNewIDs))).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if p, _ := strconv.Atoi(os.Getenv("ETHER_SYNC_WALK_PAGES")); p > 0 {
			pages = p
		}
	} else {
		db = store.OpenTest(t)
		shape := reporterCatalogue(1, 100)
		if err := seedReporterCatalogue(t.Context(), db, shape); err != nil {
			t.Fatal(err)
		}
		stored = int64(shape.movies)
	}
	c, err := New(db, nil, config.Catalog{MinVotes: 50}, nil)
	if err != nil {
		t.Fatal(err)
	}
	postgres := store.DialectOf(db) == store.Postgres
	f := &walkTMDB{pages: pages, stored: stored}
	c.SetTMDB(f)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	resumed, err := c.resumeSync(untilWritten(ctx))
	if err != nil {
		t.Fatal(err)
	}
	stop := c.FollowCatalogueChanges(nil, nil)
	defer stop()
	if !postgres {
		// File-backed fixtures reach the WAL budget. Run the same runtime
		// checkpoint loop that the server uses to release waiting writers.
		checkpointDone := make(chan struct{})
		go func() {
			defer close(checkpointDone)
			store.RunCheckpointer(ctx, db, nil, func(err error) { t.Error(err) })
		}()
		defer func() {
			cancel()
			<-checkpointDone
		}()
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	var writerErrs []error
	var writerMu sync.Mutex
	var localWrites, detailWrites atomic.Int64
	fail := func(err error) {
		writerMu.Lock()
		writerErrs = append(writerErrs, err)
		writerMu.Unlock()
	}
	running := func() bool {
		select {
		case <-done:
			return false
		default:
			return true
		}
	}
	// A local scan writes detail rows of stored movies the walk also
	// updates, and of new ones, with the same words and genres.
	wg.Go(func() {
		for round := int64(0); running(); round++ {
			if err := store.WaitWALBudget(ctx, db); err != nil {
				fail(fmt.Errorf("local page %d admission: %w", round, err))
				return
			}
			var items []upsertItem
			for i := range int64(8) {
				id := 1 + (round*8+i)*104729%max(stored, 1)
				items = append(items, upsertItem{t: walkDetailMovie(id, round), o: upsertOpts{browsable: true, detail: true}})
			}
			items = append(items, upsertItem{t: walkDetailMovie(walkNewIDs+1_000_000+round, round), o: upsertOpts{browsable: true, detail: true}})
			if err := c.writeLocalPage(ctx, items, false); err != nil {
				fail(fmt.Errorf("local page %d: %w", round, err))
				return
			}
			localWrites.Add(1)
		}
	})
	// A detail refresh rewrites the titles the walk is storing.
	wg.Go(func() {
		for round := int64(0); running(); round++ {
			var titles []core.Title
			for i := range int64(4) {
				n := (round*4 + i) % int64(pages*20)
				id := walkNewIDs + n
				if n%2 == 0 && stored > 0 {
					id = 1 + (n*7919)%stored
				}
				titles = append(titles, walkDetailMovie(id, round))
			}
			if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true, detail: true}); err != nil {
				fail(fmt.Errorf("detail refresh %d: %w", round, err))
				return
			}
			detailWrites.Add(1)
		}
	})
	// The daily rank rebuild.
	wg.Go(func() {
		if _, err := c.RebuildRank(ctx); err != nil {
			fail(fmt.Errorf("rebuild rank: %w", err))
		}
	})

	walkCtx, stats := store.WithQueryStats(resumed)
	var storedTitles, flushes atomic.Int64
	var maxPerTitle, maxShare float64
	var lastQueries, lastStored, lastPieces int64
	w := newSyncWriter(c)
	w.onStored = func(core.Title) { storedTitles.Add(1) }
	spec := c.voteWalk(false)
	spec.hasExport = true
	// Statements batch by batch (the flush hook runs once a batch is stored and
	// its resume point saved), against what its titles and its pieces may cost.
	walkErr := c.walkDiscover(walkCtx, spec, flushCounter{walkSink: w, flushed: func() {
		flushes.Add(1)
		q, n, pieces := stats.Queries(), storedTitles.Load(), stats.WriteTransactions()
		if n > lastStored {
			maxPerTitle = max(maxPerTitle, float64(q-lastQueries)/float64(n-lastStored))
			most := walkStatementsPerTitle*(n-lastStored) + walkStatementsPerPiece*(pieces-lastPieces)
			maxShare = max(maxShare, float64(q-lastQueries)/float64(most))
		}
		lastQueries, lastStored, lastPieces = q, n, pieces
	}})
	close(done)
	wg.Wait()
	if walkErr != nil {
		t.Fatalf("walk: %v", walkErr)
	}
	for _, err := range writerErrs {
		t.Error(err)
	}
	if got, want := storedTitles.Load(), int64(pages*20); got != want {
		t.Fatalf("walk stored %d titles, want %d", got, want)
	}
	if localWrites.Load() == 0 || detailWrites.Load() == 0 {
		t.Fatalf("writers made %d local and %d detail writes during the walk", localWrites.Load(), detailWrites.Load())
	}
	if postgres && c.abortedWrites.Load() != 0 {
		t.Fatalf("%d catalogue writes were aborted and retried, want none", c.abortedWrites.Load())
	}
	// The pass is recorded done, so a resumed sync reads none of it again.
	r := resumed.Value(syncResumeKey{}).(*syncResume)
	if !r.Passes["false/votes"] {
		t.Fatalf("vote pass not recorded done: %+v", r)
	}
	t.Logf("pages=%d stored=%d flushes=%d pieces=%d share of the limit=%.2f statements/title max=%.1f total=%.1f local=%d detail=%d fixture_movies=%d",
		pages, storedTitles.Load(), flushes.Load(), lastPieces, maxShare, maxPerTitle, float64(stats.Queries())/float64(storedTitles.Load()),
		localWrites.Load(), detailWrites.Load(), stored)
	// Each title costs the same few statements however large the catalogue
	// is: a batch's statements are per title and piece, never per stored row.
	if maxShare > 1 {
		t.Fatalf("a batch ran %.2f times the statements its titles and pieces may cost", maxShare)
	}
}

// The ceiling on a sync batch's statements. Both are constants: they do not
// depend on the catalogue's size. A batch is written in pieces, one transaction
// each, and a machine where one takes long gets smaller ones (summaryPace). So
// what a commit costs, about 70 statements on SQLite, counts for each piece.
const (
	walkStatementsPerTitle = 9
	walkStatementsPerPiece = 75
)

func walkDetailMovie(id, round int64) core.Title {
	return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: fmt.Sprintf("Walk Starlight %d", id),
		Summary: fmt.Sprintf("Round %d", round), Released: time.Date(2015, 5, 1, 0, 0, 0, 0, time.UTC),
		Genres: []string{"Drama", fmt.Sprintf("Genre %d", id%3)}, VoteCount: 900, Popularity: 12}
}

// flushCounter reports each stored batch of a walk.
type flushCounter struct {
	walkSink
	flushed func()
}

func (f flushCounter) setFlushHook(fn func(context.Context) error) {
	if fn == nil {
		f.walkSink.setFlushHook(nil)
		return
	}
	f.walkSink.setFlushHook(func(ctx context.Context) error {
		err := fn(ctx)
		if err == nil {
			f.flushed()
		}
		return err
	})
}
