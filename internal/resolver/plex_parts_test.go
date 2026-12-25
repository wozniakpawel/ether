package resolver

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/store"
)

// #1730: a search answer's Parts are published before its releases reach
// pre-play metadata. Releases that already have their Parts need no writer,
// so a background writer holding SQLite's only writer cannot make the answer
// fail and be dropped; a new release waits for its turn instead of failing
// after a second.
func TestPublishSearchPartsBesideABackgroundWriter(t *testing.T) {
	// The clock is the bubble's: the background writer holds for longer
	// than the former one-second deadline without the test waiting.
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		s := New(nil, nil, db, testCfg(), Options{})
		defer s.Close()
		key := core.MovieKey(603)
		known := []core.Release{{ID: "release-a"}, {ID: "release-b"}}
		if !s.publishSearchParts(ctx, key, known) {
			t.Fatal("first publish failed")
		}
		hold, err := db.BeginTx(store.WithBackgroundDB(ctx), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := hold.ExecContext(ctx, `INSERT INTO plex_release_parts(rating_key,release_id) VALUES(?,?)`, key, "background"); err != nil {
			t.Fatal(err)
		}
		// Known releases: published while the background writer holds.
		if !s.publishSearchParts(ctx, key, append(known, known[0])) {
			t.Fatal("republishing known releases failed behind a background writer")
		}
		// A new release queues behind the holder and is published when it
		// ends.
		done := make(chan bool, 1)
		go func() { done <- s.publishSearchParts(ctx, key, append(known, core.Release{ID: "release-c"})) }()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("a new release was published while the background writer held")
		default:
		}
		time.Sleep(3 * time.Second)
		if err := hold.Commit(); err != nil {
			t.Fatal(err)
		}
		if !<-done {
			t.Fatal("a new release's publish failed behind a background writer")
		}
		missing, err := partids.Unpublished(ctx, db, key, []string{"release-a", "release-c", "release-c", "background", "release-d"})
		if err != nil {
			t.Fatal(err)
		}
		if len(missing) != 1 || missing[0] != "release-d" {
			t.Fatalf("unpublished = %v, want [release-d]", missing)
		}
	})
}

func openSearchPartsTestDB(t *testing.T) *sql.DB {
	t.Helper()
	if os.Getenv(store.TestPostgresEnv) != "" {
		return store.OpenTest(t)
	}
	// A disk-backed WAL fixture lets the lookup read beside a writer.
	return openTestDB(t)
}

func TestPlexAutoTapHandsOffWhileSearchPartsWaitForWriter(t *testing.T) {
	db := openSearchPartsTestDB(t)
	row := rel("cold-source", "Severance.S01E01.1080p.WEB-DL.DD5.1.H264-GROUP", 3000)
	idx := &gatedStreamIndexer{
		batch1: []core.Release{row}, batch1Sent: make(chan struct{}), releaseSlow: closedDone,
	}
	cfg := testCfg()
	cfg.Resolver.OptimisticStart = true
	s := New(idx, fakeHealth{}, db, cfg, Options{})
	t.Cleanup(func() { _ = s.Close() })
	title := &core.Title{
		Key: core.EpisodeKey(95396, 1, 1), Type: core.TypeEpisode,
		Title: "Good News About Hell", ShowTitle: "Severance", ShowYear: 2022,
		ShowIDs: core.IDs{TMDB: 95396}, Season: 1, Episode: 1, Runtime: 60 * time.Minute,
	}
	search := searchRequestFor(title)
	guard, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	hold, err := db.BeginTx(store.WithBackgroundDB(guard), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback()
	// SQLite holds the writer gate. PostgreSQL waits for this exact key's
	// uncommitted unique entry. Roll back so the search must publish it.
	if err := partids.Publish(guard, hold, title.Key, []string{row.ID}); err != nil {
		t.Fatal(err)
	}
	caps := webCaps()
	caps.Protocol = "plex"
	caps.Product, caps.Platform = "Plex for Android (TV)", "Android"
	caps.DeviceName, caps.Version = "Sony BRAVIA", "2026.24.1"
	tap := core.WithPlexTapPreparation(core.WithExplicitPlay(guard))
	ctx, cancel := context.WithTimeout(tap, 8*time.Second)
	defer cancel()
	prep := newSearchPreparation(ctx, s, core.ResolveRequest{Title: title, Client: caps}, search, SelectProfile(cfg.Quality, caps, nil), "", false)
	defer prep.close()
	rows, _, err := s.searchCached(context.WithValue(ctx, searchPreparationKey{}, prep), search, false)
	if err != nil || len(rows) != 1 || rows[0].ID != row.ID {
		t.Fatalf("Auto handoff while the writer is held: rows=%v err=%v", rows, err)
	}
	live := s.activeLiveSearch(searchCacheKey(search))
	if live == nil {
		t.Fatal("the search ended before its Parts were published")
	}
	cancel()
	// Somebody else plays the same title, or presses Play again.
	again, stopAgain := context.WithTimeout(tap, 5*time.Second)
	defer stopAgain()
	second := newSearchPreparation(again, s, core.ResolveRequest{Title: title, Client: caps}, search, SelectProfile(cfg.Quality, caps, nil), "", false)
	defer second.close()
	rows, _, err = s.searchCached(context.WithValue(again, searchPreparationKey{}, second), search, false)
	if err != nil || len(rows) != 1 || rows[0].ID != row.ID {
		t.Fatalf("a second Play while the writer is held: rows=%v err=%v", rows, err)
	}
	// Whoever has tried every copy hears at once that there are no more.
	second.live = live
	if extra := second.nextResults(again, rows, true); len(extra) != 0 || again.Err() != nil {
		t.Fatalf("after the last copy: %v more, %v", len(extra), again.Err())
	}
	if rows := s.peekLiveSearch(searchCacheKey(search)); len(rows) != 0 {
		t.Fatalf("live offers included uncommitted Parts: %v", rows)
	}
	if _, ok := s.searchEntryFor(search); ok {
		t.Fatal("cache exposed the result while its Part was still uncommitted")
	}
	_, _, done, changed := live.snapshot()
	if done {
		t.Fatal("the live search finished before its Parts were published")
	}
	if err := hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	for !done {
		select {
		case <-changed:
		case <-guard.Done():
			t.Fatalf("waiting for Parts and final search publication: %v", guard.Err())
		}
		_, _, done, changed = live.snapshot()
	}
	entry, ok := s.searchEntryFor(search)
	if !ok || len(entry.results) != 1 || entry.results[0].ID != row.ID {
		t.Fatalf("published search cache = %+v, present=%v", entry, ok)
	}
	var id int64
	if err := db.QueryRowContext(guard, `SELECT id FROM plex_release_parts WHERE rating_key=? AND release_id=?`, title.Key, row.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	part := partids.EncodeRelease(id, true)
	if key, release, ok := partids.LookupRelease(guard, db, part); !ok || key != title.Key || release != partids.ReleaseChoicePrefix+row.ID {
		t.Fatalf("Part %d resolved to key=%v release=%q present=%v", part, key, release, ok)
	}
}

type finalAnswerIndexer struct{ fakeIndexer }

func (i *finalAnswerIndexer) SearchWith(ctx context.Context, req core.SearchRequest, _ func([]core.Release)) ([]core.Release, error) {
	return i.Search(ctx, req)
}

func TestFailedFinalPartsStayPrivateToAutoPlayback(t *testing.T) {
	db := openSearchPartsTestDB(t)
	ctx, cancel := context.WithTimeout(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), 8*time.Second)
	defer cancel()
	// Fail only the final release's insert. The earlier batch remains durable
	// and gives the version subscriber a snapshot before the search finishes.
	stmt := `CREATE TRIGGER reject_final_part BEFORE INSERT ON plex_release_parts
		WHEN NEW.release_id = 'failed-final' BEGIN SELECT RAISE(ABORT, 'test Part failure'); END`
	if store.DialectOf(db) == store.Postgres {
		stmt = `ALTER TABLE plex_release_parts ADD CHECK (release_id <> 'failed-final')`
	}
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		t.Fatal(err)
	}
	committed := rel("committed-batch", "The.Signal.1999.720p.BluRay.x264-GROUP", 3000)
	failed := rel("failed-final", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000)
	idx := &finalAnswerIndexer{fakeIndexer{releases: []core.Release{committed, failed}}}
	cfg := testCfg()
	s := New(idx, fakeHealth{}, db, cfg, Options{})
	t.Cleanup(func() { _ = s.Close() })
	title, caps := matrixTitle(), webCaps()
	search := s.titleSearchRequest(title)
	req := core.ResolveRequest{Title: title, Client: caps}
	prep := newSearchPreparation(ctx, s, req, search, SelectProfile(cfg.Quality, caps, nil), "", false)
	defer prep.close()
	prep.shareSearch = true
	ls, _ := s.startLiveSearch(search, true, prep.shareKey, true)
	defer s.finishLiveSearch(ls, nil)
	if follower, joined := s.startLiveSearch(search, true, prep.shareKey, true); !joined || follower != ls {
		t.Fatal("matching Auto follower did not join")
	}
	ls.add(s, []core.Release{committed})
	firstSnapshot := make(chan struct{}, 1)
	type watchResult struct {
		err       error
		sawFailed bool
	}
	watched := make(chan watchResult, 1)
	go func() {
		var result watchResult
		result.err = s.WatchVersionSlots(ctx, req, core.MaxVariants, nil, func(offers []core.ReleaseVariant) {
			result.sawFailed = result.sawFailed || slices.ContainsFunc(offers, func(offer core.ReleaseVariant) bool {
				return offer.Release.ID == failed.ID
			})
			select {
			case firstSnapshot <- struct{}{}:
			default:
			}
		})
		watched <- result
	}()
	select {
	case <-firstSnapshot:
	case result := <-watched:
		t.Fatalf("subscriber exited before observing the live search: %v", result.err)
	case <-ctx.Done():
		t.Fatalf("subscriber did not attach: %v", ctx.Err())
	}
	searchCtx := context.WithValue(context.WithValue(ctx, liveSearchContextKey{}, ls), searchPreparationKey{}, prep)
	rows, _, err := s.searchCached(searchCtx, search, false)
	if err != nil || len(rows) != 2 || rows[1].ID != failed.ID {
		t.Fatalf("Auto leader lost the final candidate: rows=%v err=%v", rows, err)
	}
	answer, err := prep.waitForPlaySearch(ctx, ls)
	if err != nil || answer == nil || len(answer.results) != 2 || answer.results[1].ID != failed.ID {
		t.Fatalf("Auto follower lost the final candidate: answer=%+v err=%v", answer, err)
	}
	// Those who play don't wait for the Parts. The search ends after them.
	for {
		_, _, done, changed := ls.snapshot()
		if done {
			break
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatal("the search never ended")
		}
	}
	if rows, _, done, _ := ls.snapshot(); !done || len(rows) != 1 || rows[0].ID != committed.ID {
		t.Fatalf("final public snapshot: rows=%v done=%v", rows, done)
	}
	if _, cached := s.searchEntryFor(search); cached {
		t.Fatal("failed final publication reached the shared cache")
	}
	missing, err := partids.Unpublished(ctx, db, title.Key, []string{committed.ID, failed.ID})
	if err != nil || !slices.Equal(missing, []string{failed.ID}) {
		t.Fatalf("unpublished Parts = %v, err=%v", missing, err)
	}
	select {
	case result := <-watched:
		if result.err != nil || result.sawFailed {
			t.Fatalf("subscriber result: %+v", result)
		}
	case <-ctx.Done():
		t.Fatalf("subscriber did not complete: %v", ctx.Err())
	}
}

func TestSeasonDerivedFinalAnswerStaysWithLookup(t *testing.T) {
	db := openSearchPartsTestDB(t)
	row := rel("season-derived", "Taskmaster.S03E05.1080p.WEB-DL.H264-GROUP", 3000)
	s := New(&fakeIndexer{releases: []core.Release{row}}, nil, db, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	title := refillEpisode(5)
	search := s.titleSearchRequest(title)
	ls := s.beginLiveSearch(search)
	ctx := core.WithSeasonLookup(context.WithValue(t.Context(), liveSearchContextKey{}, ls))
	rows, _, err := s.searchCached(ctx, search, false)
	if err != nil || len(rows) != 1 || rows[0].ID != row.ID {
		t.Fatalf("season lookup lost its episode candidate: rows=%v err=%v", rows, err)
	}
	if rows, _, done, _ := ls.snapshot(); !done || len(rows) != 0 {
		t.Fatalf("final public snapshot from a season lookup: rows=%v done=%v", rows, done)
	}
	if _, cached := s.searchEntryFor(search); cached {
		t.Fatal("season result entered the per-episode search cache")
	}
}
