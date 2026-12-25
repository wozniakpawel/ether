package resolver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

type identityTestIndexer struct {
	mu      sync.Mutex
	results []core.Release
	nzbs    map[string][]byte
	fetchFn func(core.Release) ([]byte, error)
	grabs   []string
}

func (ix *identityTestIndexer) Name() string { return "identity-test" }

func (ix *identityTestIndexer) Search(_ context.Context, _ core.SearchRequest) ([]core.Release, error) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	out := make([]core.Release, len(ix.results))
	copy(out, ix.results)
	return out, nil
}

func (ix *identityTestIndexer) FetchNZB(_ context.Context, rel core.Release) ([]byte, error) {
	ix.mu.Lock()
	ix.grabs = append(ix.grabs, rel.ID)
	fn := ix.fetchFn
	data := ix.nzbs[rel.ID]
	ix.mu.Unlock()
	if fn != nil {
		return fn(rel)
	}
	if data == nil {
		return nil, &newznab.APIError{Code: 404, Description: "not found"}
	}
	return data, nil
}

func (ix *identityTestIndexer) grabIDs() []string {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return append([]string(nil), ix.grabs...)
}

type identityTestHealth struct {
	mu      sync.Mutex
	verdict map[string]error // releaseID -> nil (healthy) or error
	checks  []string
}

func (h *identityTestHealth) Check(ctx context.Context, payload []byte) (bool, error) {
	return h.CheckRelease(ctx, "", payload)
}

func (h *identityTestHealth) CheckRelease(_ context.Context, releaseID string, _ []byte) (bool, error) {
	h.mu.Lock()
	h.checks = append(h.checks, releaseID)
	err, exists := h.verdict[releaseID]
	h.mu.Unlock()
	if !exists {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (h *identityTestHealth) checkedIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.checks...)
}

func TestCanceledPlaybackPersistsConfirmedMissingNZB(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	play, cancel := context.WithCancel(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback))
	defer cancel()
	health := preparedHealthFunc(func(context.Context, []byte) (bool, error) {
		cancel()
		return false, core.ErrSampledArticlesAbsent
	})
	svc := New(nil, health, db, testCfg(), Options{})
	defer svc.Close()
	data := sampleNZBXML("poster", 1600000000, "missing@example.com")
	release := core.Release{ID: "routed", Protocol: core.ProtocolUsenet}
	res := &core.Resolution{Release: release, NZB: data}
	if err := svc.VerifyPlaybackResolution(play, res); !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("playback check = %v, want missing", err)
	}
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	cid := nzb.ContentID(data)
	var got string
	if err := db.QueryRowContext(ctx, "SELECT content_id FROM resolver_bad WHERE release_id=?", release.ID).Scan(&got); err != nil || got != cid || cid == "" {
		t.Fatalf("bad release content ID = %q, %v, want %q", got, err, cid)
	}
	reloaded := New(nil, nil, db, testCfg(), Options{})
	defer reloaded.Close()
	other := core.Release{ID: "direct", Protocol: core.ProtocolUsenet, ContentID: cid}
	if !reloaded.isBadRelease(other) || !reloaded.recentlyFailedRelease(other) {
		t.Fatal("both durable marks must apply to the same NZB on another route")
	}
}

func sampleNZBXML(poster string, unixSec int64, msgIDs ...string) []byte {
	var segs string
	for i, id := range msgIDs {
		segs += fmt.Sprintf(`<segment bytes="1000000" number="%d">%s</segment>`, i+1, id)
	}
	return []byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
  <file poster=%q date="%d" subject="Movie.2020.1080p.BluRay.x264-GRP (1/1)">
    <groups><group>alt.binaries.movies</group></groups>
    <segments>%s</segments>
  </file>
</nzb>`, poster, unixSec, segs))
}

func openResolverTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatalf("store.OpenMemory: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func testMovieTitle() *core.Title {
	return &core.Title{
		Key:      core.MovieKey(4242),
		Type:     core.TypeMovie,
		Title:    "Test Movie",
		Year:     2020,
		Runtime:  100 * time.Minute,
		Language: "en",
	}
}

func TestCrossIndexerBlocklistAndMigration8(t *testing.T) {
	ctx := context.Background()
	db := openResolverTestDB(t)
	now := time.Date(2026, 11, 19, 15, 0, 0, 0, time.UTC)
	upload := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	sharedNZB := sampleNZBXML("poster1@usenet.example", upload.Unix(), "part1@usenet.example", "part2@usenet.example")
	distinctNZB := sampleNZBXML("poster2@usenet.example", upload.Add(-48*time.Hour).Unix(), "healthy1@usenet.example", "healthy2@usenet.example")

	relIdxA := core.Release{
		ID:         "sha1-idxA-guid1",
		GUID:       "guid1",
		Indexer:    "IndexerA",
		IndexerID:  "ix-a",
		Name:       "Test.Movie.2020.1080p.BluRay.x264-GRP",
		Size:       8_000_000_000,
		PubDate:    upload.Add(2 * time.Hour),
		UsenetDate: upload,
		Poster:     "poster1@usenet.example",
	}
	// Same Usenet post on Indexer B: different GUID/ID, slightly different yEnc byte count (~2%), same poster & upload day.
	relIdxBPreFetch := core.Release{
		ID:         "sha1-idxB-guid2",
		GUID:       "guid2",
		Indexer:    "IndexerB",
		IndexerID:  "ix-b",
		Name:       "Test.Movie.2020.1080p.BluRay.x264-GRP-Obfuscated",
		Size:       8_120_000_000,
		PubDate:    upload.Add(5 * time.Hour),
		UsenetDate: upload.Add(30 * time.Minute),
		Poster:     "Poster1@usenet.example",
	}
	// Same Usenet post on Indexer C, which omitted poster in search feed so identity is discovered only from NZB message-IDs.
	relIdxCPostFetch := core.Release{
		ID:        "sha1-idxC-guid3",
		GUID:      "guid3",
		Indexer:   "IndexerC",
		IndexerID: "ix-c",
		Name:      "Test.Movie.2020.1080p.WEB-DL.DDP5.1.H.264-OTHER",
		Size:      5_000_000_000,
		PubDate:   upload,
	}
	relHealthy := core.Release{
		ID:         "sha1-idxD-healthy",
		GUID:       "guid4",
		Indexer:    "IndexerD",
		IndexerID:  "ix-d",
		Name:       "Test.Movie.2020.720p.BluRay.x264-GOOD",
		Size:       4_200_000_000,
		PubDate:    upload,
		UsenetDate: upload.Add(-48 * time.Hour),
		Poster:     "poster2@usenet.example",
	}

	ix := &identityTestIndexer{
		results: []core.Release{relIdxA},
		nzbs: map[string][]byte{
			relIdxA.ID:          sharedNZB,
			relIdxBPreFetch.ID:  sharedNZB,
			relIdxCPostFetch.ID: sharedNZB,
			relHealthy.ID:       distinctNZB,
		},
	}
	health := &identityTestHealth{}
	cfg := config.Defaults("")
	svc := New(ix, health, db, cfg, Options{Now: func() time.Time { return now }})
	movie := testMovieTitle()

	// Resolve Indexer A first so its NZB content identity is learned, then mark it bad (as mid-stream failover does).
	res1, err := svc.Resolve(ctx, core.ResolveRequest{Title: movie})
	if err != nil {
		t.Fatalf("initial Resolve: %v", err)
	}
	if res1.Release.ID != relIdxA.ID {
		t.Fatalf("winner = %q, want %q (per-indexer ID preserved)", res1.Release.ID, relIdxA.ID)
	}
	if res1.Release.ContentID != nzb.ContentID(sharedNZB) {
		t.Fatalf("Release.ContentID = %q, want %q", res1.Release.ContentID, nzb.ContentID(sharedNZB))
	}
	if err := svc.MarkBad(ctx, relIdxA.ID, "missing articles mid-stream"); err != nil {
		t.Fatalf("MarkBad: %v", err)
	}
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatalf("flushBookkeeping: %v", err)
	}
	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Restart a fresh Service on the same SQLite database; Indexer B & C offer the same dead post under new GUIDs.
	ix2 := &identityTestIndexer{
		results: []core.Release{relIdxBPreFetch, relIdxCPostFetch, relHealthy},
		nzbs:    ix.nzbs,
	}
	health2 := &identityTestHealth{}
	svc2 := New(ix2, health2, db, cfg, Options{Now: func() time.Time { return now.Add(time.Minute) }})
	defer svc2.Close()

	res2, err := svc2.Resolve(ctx, core.ResolveRequest{Title: movie})
	if err != nil {
		t.Fatalf("second Resolve after restart: %v", err)
	}
	if res2.Release.ID != relHealthy.ID {
		t.Fatalf("expected healthy distinct post %q, got %q", relHealthy.ID, res2.Release.ID)
	}
	for _, grabbed := range ix2.grabIDs() {
		if grabbed == relIdxBPreFetch.ID {
			t.Fatalf("Indexer B copy %q matched pre-fetch content identity and should not have been grabbed", relIdxBPreFetch.ID)
		}
	}
	for _, checked := range health2.checkedIDs() {
		if checked == relIdxBPreFetch.ID || checked == relIdxCPostFetch.ID {
			t.Fatalf("blocklisted post %q should never have reached NNTP health check", checked)
		}
	}

	// Blocklist display still preserves the original per-indexer Release.ID.
	entries, total, err := svc2.Blocklist(ctx, BlockFilter{})
	if err != nil || total != 1 || entries[0].ReleaseID != relIdxA.ID {
		t.Fatalf("Blocklist = (%v, %d, %v), want single entry for %q", entries, total, err, relIdxA.ID)
	}

	// Unblocking clears the cross-indexer content block too.
	if _, err := svc2.Unblock(ctx, relIdxA.ID); err != nil {
		t.Fatalf("Unblock: %v", err)
	}
	if svc2.isBadRelease(relIdxBPreFetch) {
		t.Fatal("expected Indexer B copy to be unblocked after Unblock")
	}
}

func TestCrossIndexerVerifiedHealthAndFailedGrabMemory(t *testing.T) {
	ctx := context.Background()
	db := openResolverTestDB(t)
	now := time.Date(2026, 11, 19, 15, 0, 0, 0, time.UTC)
	upload := time.Date(2026, 11, 19, 8, 0, 0, 0, time.UTC)

	deadNZB := sampleNZBXML("deadposter@usenet.example", upload.Unix(), "dead-seg-1@usenet.example")
	goodNZB := sampleNZBXML("goodposter@usenet.example", upload.Unix(), "good-seg-1@usenet.example")

	deadIdxA := core.Release{
		ID: "dead-a", GUID: "g-dead-a", Indexer: "IdxA", IndexerID: "ix-a",
		Name: "Test.Movie.2020.1080p.Remux.AVC.DTS-HD.MA.5.1-GRP", Size: 20_000_000_000,
		PubDate: upload, UsenetDate: upload, Poster: "deadposter@usenet.example",
	}
	deadIdxB := core.Release{
		ID: "dead-b", GUID: "g-dead-b", Indexer: "IdxB", IndexerID: "ix-b",
		Name: "Test.Movie.2020.1080p.Remux.AVC.DTS-HD.MA.5.1-GRP-xpost", Size: 20_100_000_000,
		PubDate: upload, UsenetDate: upload, Poster: "deadposter@usenet.example",
	}
	goodIdxA := core.Release{
		ID: "good-a", GUID: "g-good-a", Indexer: "IdxA", IndexerID: "ix-a",
		Name: "Test.Movie.2020.1080p.BluRay.x264-GOOD", Size: 8_000_000_000,
		PubDate: upload, UsenetDate: upload, Poster: "goodposter@usenet.example",
	}
	goodIdxB := core.Release{
		ID: "good-b", GUID: "g-good-b", Indexer: "IdxB", IndexerID: "ix-b",
		Name: "Test.Movie.2020.1080p.BluRay.x264-GOOD", Size: 8_050_000_000,
		PubDate: upload, UsenetDate: upload, Poster: "goodposter@usenet.example",
	}

	ix1 := &identityTestIndexer{
		results: []core.Release{deadIdxA, goodIdxA},
		nzbs: map[string][]byte{
			deadIdxA.ID: deadNZB,
			goodIdxA.ID: goodNZB,
		},
	}
	health1 := &identityTestHealth{
		verdict: map[string]error{
			deadIdxA.ID: core.ErrArticleMissing,
			goodIdxA.ID: nil,
		},
	}
	cfg := config.Defaults("")
	svc1 := New(ix1, health1, db, cfg, Options{Now: func() time.Time { return now }})
	movie := testMovieTitle()

	res1, err := svc1.Resolve(ctx, core.ResolveRequest{Title: movie})
	if err != nil {
		t.Fatalf("Resolve 1: %v", err)
	}
	if res1.Release.ID != goodIdxA.ID {
		t.Fatalf("winner = %q, want %q", res1.Release.ID, goodIdxA.ID)
	}
	if err := svc1.flushBookkeeping(ctx); err != nil {
		t.Fatalf("flushBookkeeping: %v", err)
	}
	if err := svc1.Close(); err != nil {
		t.Fatalf("Close svc1: %v", err)
	}

	// Advance past in-memory failedHealthTTL (2m) and restart:
	// - deadIdxB (same dead post on Indexer B) is skipped via durable resolver_failed_grabs without grabbing!
	// - goodIdxB (same verified post on Indexer B) reuses resolver_verified without running a second NNTP check!
	now2 := now.Add(10 * time.Minute)
	ix2 := &identityTestIndexer{
		results: []core.Release{deadIdxB, goodIdxB},
		nzbs: map[string][]byte{
			deadIdxB.ID: deadNZB,
			goodIdxB.ID: goodNZB,
		},
	}
	health2 := &identityTestHealth{
		verdict: map[string]error{
			deadIdxB.ID: core.ErrArticleMissing,
			goodIdxB.ID: nil,
		},
	}
	svc2 := New(ix2, health2, db, cfg, Options{Now: func() time.Time { return now2 }})
	defer svc2.Close()

	res2, err := svc2.Resolve(ctx, core.ResolveRequest{Title: movie})
	if err != nil {
		t.Fatalf("Resolve 2: %v", err)
	}
	if res2.Release.ID != goodIdxB.ID {
		t.Fatalf("winner = %q, want %q", res2.Release.ID, goodIdxB.ID)
	}
	for _, grabbed := range ix2.grabIDs() {
		if grabbed == deadIdxB.ID {
			t.Fatalf("dead post %q was grabbed on Indexer B despite failed-grab memory", deadIdxB.ID)
		}
	}
	if len(health2.checkedIDs()) != 0 {
		t.Fatalf("expected 0 NNTP health checks for already-verified post on Indexer B, got %v", health2.checkedIDs())
	}
}

func TestRepostGroupingOneGrabOneSlotAndQuietFallback(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 19, 15, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)

	// Group 1 (1080p WEB-DL): three near-duplicate reposts within ±10% size:
	// - g1Best: highest custom/revision rank (PROPER), will fail health in subtest B
	// - g1SameDeadPost: same dead Usenet upload on another indexer (same poster+day+size bucket)
	// - g1FreshRepost: genuine repost by a different poster/day with healthy articles
	g1Best := core.Release{
		ID: "g1-best", GUID: "g1-1", Indexer: "IdxA", IndexerID: "ix-a",
		Name: "Test.Movie.2020.PROPER.1080p.WEB-DL.DDP5.1.H.264-FLUX", Size: 5_000_000_000,
		PubDate: t1, UsenetDate: t1, Poster: "orig@usenet.example",
	}
	g1SameDeadPost := core.Release{
		ID: "g1-same-dead", GUID: "g1-2", Indexer: "IdxB", IndexerID: "ix-b",
		Name: "test movie (2020) proper 1080p web-dl ddp5.1 h264-FLUX-Obfuscated", Size: 5_050_000_000,
		PubDate: t1, UsenetDate: t1, Poster: "orig@usenet.example",
	}
	g1FreshRepost := core.Release{
		ID: "g1-fresh-repost", GUID: "g1-3", Indexer: "IdxC", IndexerID: "ix-c",
		Name: "Test.Movie.2020.1080p.WEB-DL.DDP5.1.H.264-NTb-AsRequested-xpost.mkv", Size: 4_700_000_000,
		PubDate: t2, UsenetDate: t2, Poster: "reposter@usenet.example",
	}

	// Group 2 (720p BluRay): two near-duplicate reposts within ±10%.
	g2Best := core.Release{
		ID: "g2-best", GUID: "g2-1", Indexer: "IdxA", IndexerID: "ix-a",
		Name: "Test.Movie.2020.PROPER.720p.BluRay.DTS.x264-SPARKS", Size: 4_200_000_000,
		PubDate: t2, UsenetDate: t2, Poster: "sparks@usenet.example",
	}
	g2Dup := core.Release{
		ID: "g2-dup", GUID: "g2-2", Indexer: "IdxB", IndexerID: "ix-b",
		Name: "Test Movie 2020 720p BluRay DTS x264-DRONES-Scrambled", Size: 4_000_000_000,
		PubDate: t1, UsenetDate: t1, Poster: "drones@usenet.example",
	}

	// Group 3 (1080p WEB-DL but >10% larger, so NOT in Group 1).
	g3DistinctSize := core.Release{
		ID: "g3-large", GUID: "g3-1", Indexer: "IdxA", IndexerID: "ix-a",
		Name: "Test.Movie.2020.1080p.WEB-DL.DDP5.1.H.264-BIG", Size: 7_500_000_000,
		PubDate: t1, UsenetDate: t1, Poster: "big@usenet.example",
	}

	nzbs := map[string][]byte{
		g1Best.ID:         sampleNZBXML("orig@usenet.example", t1.Unix(), "g1-dead@usenet.example"),
		g1SameDeadPost.ID: sampleNZBXML("orig@usenet.example", t1.Unix(), "g1-dead@usenet.example"),
		g1FreshRepost.ID:  sampleNZBXML("reposter@usenet.example", t2.Unix(), "g1-fresh@usenet.example"),
		g2Best.ID:         sampleNZBXML("sparks@usenet.example", t2.Unix(), "g2-best@usenet.example"),
		g2Dup.ID:          sampleNZBXML("drones@usenet.example", t1.Unix(), "g2-dup@usenet.example"),
		g3DistinctSize.ID: sampleNZBXML("big@usenet.example", t1.Unix(), "g3-big@usenet.example"),
	}

	t.Run("healthy leader uses one grab and each group takes one failover slot", func(t *testing.T) {
		ix := &identityTestIndexer{
			results: []core.Release{g1FreshRepost, g1Best, g1SameDeadPost, g2Dup, g2Best, g3DistinctSize},
			nzbs:    nzbs,
		}
		health := &identityTestHealth{}
		svc := New(ix, health, nil, config.Defaults(""), Options{Now: func() time.Time { return now }})
		defer svc.Close()

		res, err := svc.Resolve(ctx, core.ResolveRequest{Title: testMovieTitle()})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.Release.ID != g1Best.ID {
			t.Fatalf("winner = %q, want best-ranked member %q", res.Release.ID, g1Best.ID)
		}
		if grabs := ix.grabIDs(); len(grabs) != 1 || grabs[0] != g1Best.ID {
			t.Fatalf("expected exactly 1 health-check grab for %q, got %v", g1Best.ID, grabs)
		}
		// Alternates must have 1 slot for Group 3 and 1 slot for Group 2 — no duplicates from Group 1 or Group 2.
		if len(res.Alternates) != 2 {
			t.Fatalf("Alternates = %v (len %d), want 2 (one per other group)", res.Alternates, len(res.Alternates))
		}
		for _, alt := range res.Alternates {
			if alt.ID == g1FreshRepost.ID || alt.ID == g1SameDeadPost.ID || alt.ID == g2Dup.ID {
				t.Fatalf("unexpected duplicate group member %q in Alternates: %v", alt.ID, res.Alternates)
			}
		}
	})

	t.Run("dead leader skips same-content copy and promotes healthy quiet fallback", func(t *testing.T) {
		ix := &identityTestIndexer{
			results: []core.Release{g1Best, g1SameDeadPost, g1FreshRepost, g2Best},
			nzbs:    nzbs,
		}
		health := &identityTestHealth{
			verdict: map[string]error{
				g1Best.ID:         core.ErrArticleMissing,
				g1SameDeadPost.ID: core.ErrArticleMissing,
				g1FreshRepost.ID:  nil,
			},
		}
		svc := New(ix, health, nil, config.Defaults(""), Options{Now: func() time.Time { return now }})
		defer svc.Close()

		res, err := svc.Resolve(ctx, core.ResolveRequest{Title: testMovieTitle()})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if res.Release.ID != g1FreshRepost.ID {
			t.Fatalf("expected quiet fallback %q to win after leader died, got %q", g1FreshRepost.ID, res.Release.ID)
		}
		for _, grabbed := range ix.grabIDs() {
			if grabbed == g1SameDeadPost.ID {
				t.Fatalf("same dead upload %q should have been skipped via content identity, grabs=%v", g1SameDeadPost.ID, ix.grabIDs())
			}
		}
	})

	t.Run("transient NZB error is not persisted as dead post", func(t *testing.T) {
		transientErr := errors.New("NZB unavailable")
		ix := &identityTestIndexer{
			results: []core.Release{g1Best},
			fetchFn: func(core.Release) ([]byte, error) { return nil, transientErr },
		}
		svc := New(ix, &identityTestHealth{}, nil, config.Defaults(""), Options{Now: func() time.Time { return now }})
		defer svc.Close()

		if _, err := svc.Resolve(ctx, core.ResolveRequest{Title: testMovieTitle()}); err == nil {
			t.Fatal("expected error from transient NZB failure")
		}
		if svc.recentlyFailedRelease(g1Best) {
			t.Fatal("transient NZB error must not mark release in failed-grab memory")
		}
	})
}

func TestRaisingDionLegacyTVDBReleaseIdentity(t *testing.T) {
	const name = "Raising.Dion.S01E09.ISSUE.109.Storm.Killer.2160p.NF.WEB-DL.DDP5.1.Atmos.H.265-POWER"
	req := core.SearchRequest{
		Type: core.TypeEpisode, Title: "Raising Dion", Year: 2019, Season: 1, Episode: 9,
		EpisodeTitle: "ISSUE #109: Storm Killer",
		IDs:          core.IDs{TMDB: 93392, IMDB: "tt7826108", TVDB: 473968},
	}
	episode := &core.Title{Type: core.TypeEpisode, ShowTitle: req.Title, ShowIDs: req.IDs}
	rel := parsedEpisodeRel("raising-dion", name, 2400)
	rel.TitleIDs = core.IDs{TVDB: 335985}
	if got := rejectIdentity(rel, episode, req, "en-US"); got != "indexer title identifier mismatch" {
		t.Fatalf("unverified TVDB discrepancy: %q", got)
	}
	rel.TitleIDs.IMDB = req.IDs.IMDB
	rel.TitleIDs.TMDB = req.IDs.TMDB
	if got := rejectIdentity(rel, episode, req, "en-US"); got != "" {
		t.Fatalf("corroborated release rejected: %q", got)
	}
	req.Episode = 8
	if got := rejectIdentity(rel, episode, req, "en-US"); got == "" {
		t.Fatal("S01E09 release also accepted for S01E08")
	}
}

func TestRejectIdentityBroadcastDate(t *testing.T) {
	title := &core.Title{
		Type: core.TypeEpisode, ShowTitle: "Friday Night Showcase", Season: 28, Episode: 50,
		EpisodeAirDate: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC),
	}
	req := searchRequestFor(title)
	req.Daily = true
	req.BroadcastEpisodes = map[string][]core.EpisodeNumber{}
	for _, tc := range []struct {
		name, reason string
	}{
		{"Friday.Night.Showcase.S28E19.2026-12-11.1080p", ""},
		{"Friday.Night.Showcase.S28E19.2026-12-10.1080p", ""},
		{"Friday.Night.Showcase.S28E19.2026.12.12.1080p", ""},
		{"Friday.Night.Showcase.S28E50.2026-05-08.1080p", releaseparse.ReasonAirDateMismatch},
		{"Friday.Night.Showcase.S28E19.1080p", "season/episode mismatch"},
		{"Friday.Night.Showcase.S28E50.1080p", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rel := withParsed(core.Release{Name: tc.name, Protocol: core.ProtocolUsenet})
			if got := rejectIdentity(rel, title, req, "en-US"); got != tc.reason {
				t.Fatalf("rejectIdentity = %q, want %q", got, tc.reason)
			}
		})
	}
}

func TestBroadcastPinAndSavedChoiceRejectWrongDate(t *testing.T) {
	airDate := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	title := &core.Title{
		Key: core.EpisodeKey(42, 28, 50), Type: core.TypeEpisode, ShowTitle: "Friday Night Showcase",
		Season: 28, Episode: 50, Released: airDate,
	}
	// An older pin can have parsed numbers but no saved parsed date.
	wrong := core.Release{
		ID: "wrong-day", Name: "Friday.Night.Showcase.S28E50.2026-05-08.1080p",
		Protocol: core.ProtocolUsenet, Info: core.ReleaseInfo{Title: title.ShowTitle, Seasons: []int{28}, Episodes: []int{50}},
	}
	idx := &identityTestIndexer{}
	s := New(idx, fakeHealth{}, nil, testCfg(), Options{Now: func() time.Time { return airDate.Add(time.Hour) }})
	if reason := s.rememberedChoiceRejectReason(wrong, searchRequestFor(title), nil); reason != releaseparse.ReasonAirDateMismatch {
		t.Fatalf("saved choice rejection = %q", reason)
	}
	if _, err := s.Pin(t.Context(), title.Key, title.ShowTitle, wrong, ""); err != nil {
		t.Fatal(err)
	}
	res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: webCaps()})
	var pinErr *core.PinnedReleaseError
	if res != nil || !errors.As(err, &pinErr) || pinErr.Reason != releaseparse.ReasonAirDateMismatch || len(idx.grabs) != 0 {
		t.Fatalf("wrong dated pin reached playback: res=%+v err=%v grabs=%v", res, err, idx.grabs)
	}
}

type broadcastSearchIndexer struct {
	fakeIndexer
	queries []core.SearchRequest
}

func (i *broadcastSearchIndexer) Search(_ context.Context, req core.SearchRequest) ([]core.Release, error) {
	i.queries = append(i.queries, req)
	if req.Daily {
		return []core.Release{{ID: "wanted", Name: "Friday.Night.Showcase.S28E48.2026-12-11.1080p", Protocol: core.ProtocolUsenet}}, nil
	}
	return []core.Release{{ID: "old", Name: "Friday.Night.Showcase.S28E50.2026-05-08.1080p", Protocol: core.ProtocolUsenet}}, nil
}

func TestNumberedSearchLearnsAndQueriesDateOnFirstDiscovery(t *testing.T) {
	airDate := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	title := &core.Title{
		Key: core.EpisodeKey(42, 28, 50), Type: core.TypeEpisode, ShowTitle: "Friday Night Showcase",
		Season: 28, Episode: 50, Released: airDate,
	}
	idx := &broadcastSearchIndexer{}
	s := New(idx, fakeHealth{}, nil, testCfg(), Options{Now: func() time.Time { return airDate.Add(time.Hour) }})
	req := s.searchRequest(t.Context(), title)
	rows, _, err := s.searchWithNumbering(t.Context(), &req, false)
	if err != nil || len(idx.queries) != 2 || idx.queries[0].Daily || !idx.queries[1].Daily ||
		idx.queries[1].EffectiveEpisodeOrder().Source != core.MetadataTMDB {
		t.Fatalf("searches = %+v, err = %v", idx.queries, err)
	}
	if got := s.SearchEvidenceCandidate(t.Context(), title, rows); got < 0 || rows[got].ID != "wanted" {
		t.Fatalf("availability evidence did not select the date match: index=%d rows=%+v", got, rows)
	}
}

func TestBroadcastTargetKeepsReleaseNumberAsAlias(t *testing.T) {
	title := &core.Title{
		Type: core.TypeEpisode, ShowTitle: "Normal Show", Genres: []string{"Talk"}, Season: 2, Episode: 5,
		EpisodeAirDate: time.Date(2024, 5, 8, 0, 0, 0, 0, time.UTC),
	}
	req := searchRequestFor(title)
	rel := withParsed(core.Release{Name: "Normal.Show.S02E06.2024.05.08.1080p", Protocol: core.ProtocolUsenet})
	if got := rejectIdentity(rel, title, req, "en-US"); got != "" {
		t.Fatalf("a matching date was rejected: %s", got)
	}
	if target := withTarget(rel, req).Target; target == nil || target.BroadcastDate != "2024-05-08" ||
		len(target.Aliases) != 1 || target.Aliases[0] != (core.EpisodeNumber{Season: 2, Episode: 6}) {
		t.Fatalf("target did not retain the date and release number: %+v", target)
	}
}

func TestNoteChooserKeepsStrictPinAttribution(t *testing.T) {
	tr := Trace{Winner: "pinned", Pinned: "pinned"}
	noteChooser(&tr, core.ResolveRequest{Prefer: "pinned"})
	if tr.Chooser != chooserAuto || tr.ChosenVersion != "" {
		t.Fatalf("chooser = %q, chosen version = %q", tr.Chooser, tr.ChosenVersion)
	}
}

func TestDailyShowSearchLearnsFromSameShowReleasesAcrossOrders(t *testing.T) {
	clock := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }
	req := core.SearchRequest{
		Type: core.TypeEpisode, ArrTitleKey: core.ShowKey(42), Title: "Friday Night Showcase",
		Season: 28, Episode: 50, Released: clock,
	}
	var cache dailyShowCache
	dateOne := withParsed(core.Release{Name: "Friday.Night.Showcase.S28E19.2026-05-08.1080p"})
	numbered := withParsed(core.Release{Name: "Friday.Night.Showcase.S28E50.1080p"})
	unrelated := withParsed(core.Release{Name: "Unrelated.Series.2026-12-11.1080p"})
	cache.observe(req, []core.Release{numbered, unrelated}, now)
	if cache.known(req, now) {
		t.Fatal("an unrelated date established a daily naming pattern")
	}
	cache.observe(req, []core.Release{dateOne, numbered}, now)
	next := req
	next.Episode++
	next.EpisodeOrder = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	next.Released = next.Released.AddDate(0, 0, 7)
	if !cache.known(next, now) {
		t.Fatal("the next episode did not inherit the series' daily naming pattern")
	}
	next.ArrTitleKey = core.ShowKey(43)
	if cache.known(next, now) {
		t.Fatal("daily search hint leaked to another series")
	}
	clock = clock.Add(dailyShowTTL)
	if cache.known(req, now) {
		t.Fatal("old naming evidence did not expire")
	}
}

// A release titled "1992" carried the TVDB ID of the 1992 Bastard!! OVA.
// A reported ID cannot resolve this title mismatch. Distinct alternate titles
// can still recover through reported IDs.
func TestBareYearReleaseTitleNeedsMoreThanReportedIDs(t *testing.T) {
	req := core.SearchRequest{
		Type: core.TypeEpisode, Title: "Bastard!!", Year: 1992, Season: 1, Episode: 1,
		IDs: core.IDs{TMDB: 43798, IMDB: "tt0103775", TVDB: 78922},
	}
	episode := &core.Title{Type: core.TypeEpisode, ShowTitle: req.Title, ShowIDs: req.IDs}
	rel := parsedEpisodeRel("1992", "1992.S01E01.Remember.Curro.1080p.NF.WEB-DL.DDP5.1.Atmos.HEVC-Saon", 1900)
	rel.TitleIDs = core.IDs{TVDB: 78922}
	if got := rejectIdentity(rel, episode, req, "en-US"); got == "" {
		t.Fatal("a release named only by a year was accepted on a reported ID alone")
	}

	alias := parsedEpisodeRel("alias", "Basutado.Ankoku.no.Hakaishin.S01E01.1080p.BluRay.x264-GRP", 1900)
	alias.TitleIDs = core.IDs{TVDB: 78922}
	if got := rejectIdentity(alias, episode, req, "en-US"); got != "" {
		t.Fatalf("an alternate name with a matching reported ID was rejected: %q", got)
	}
}

func TestBareYearSeriesTitleAndPremiereYear(t *testing.T) {
	for _, tc := range []struct {
		title, name, want string
		year              int
	}{
		{"1923", "1923.S01E01", "", 2022},
		{"1992", "1992.S01E01.1080p.WEB-DL", "", 2024},
		{"1883", "1883.S01E01.1080p.WEB-DL", "", 2021},
		{"1923", "1923.2022.S01E01.1080p.WEB-DL", "", 2022},
		{"1923", "1923.2019.S01E01.1080p.WEB-DL", "series year mismatch", 2022},
		{"1923", "1923.1923.S01E01.1080p.WEB-DL", "series year mismatch", 2022},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := core.SearchRequest{Type: core.TypeEpisode, Title: tc.title, Year: tc.year, Season: 1, Episode: 1}
			episode := &core.Title{Type: core.TypeEpisode, ShowTitle: tc.title}
			rel := parsedEpisodeRel(tc.title, tc.name, 1900)
			if got := rejectIdentity(rel, episode, req, "en-US"); got != tc.want {
				t.Fatalf("rejectIdentity = %q, want %q", got, tc.want)
			}
			if got := seriesYearGuessed(rel, episode, req); got != (tc.want != "") {
				t.Fatalf("seriesYearGuessed = %v for a release with rejection %q", got, tc.want)
			}
		})
	}
}
func TestIdentityKeepsExplicitEpisodeNumberOnSameAirDate(t *testing.T) {
	title := &core.Title{
		Type: core.TypeEpisode, ShowTitle: "Normal Show", Season: 2, Episode: 5,
		EpisodeAirDate: time.Date(2024, 5, 8, 0, 0, 0, 0, time.UTC),
	}
	req := searchRequestFor(title)
	rel := withParsed(core.Release{Name: "Normal.Show.S02E06.2024.05.08.1080p", Protocol: core.ProtocolUsenet})
	if got := rejectIdentity(rel, title, req, "en-US"); got == "" {
		t.Fatal("a matching date overrode an explicit episode number")
	}
	if target := withTarget(rel, req).Target; target != nil {
		t.Fatalf("the conflicting number acquired a playback target: %+v", target)
	}
}

func TestDatedScriptedReleaseKeepsItsSeason(t *testing.T) {
	title := &core.Title{
		Key: core.EpisodeKey(42, 3, 1), Type: core.TypeEpisode, ShowTitle: "Normal Show",
		Season: 3, Episode: 1, EpisodeAirDate: time.Date(2024, 10, 6, 0, 0, 0, 0, time.UTC),
	}
	req := searchRequestFor(title)
	wrong := withParsed(core.Release{Name: "Normal.Show.S01E01.2024.10.06.1080p", Protocol: core.ProtocolUsenet})
	var cache dailyShowCache
	cache.observe(req, []core.Release{wrong}, time.Now)
	if cache.known(req, time.Now) {
		t.Fatal("a dated scripted release marked its show as a dated broadcast")
	}
	if got := rejectIdentity(wrong, title, req, "en-US"); got != "season/episode mismatch" {
		t.Fatalf("rejection = %q, want season/episode mismatch", got)
	}
}

func TestBroadcastIdentityUsesLocalSchedule(t *testing.T) {
	airDate := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	title := &core.Title{
		Key: core.EpisodeKey(42, 1, 6), Type: core.TypeEpisode, ShowTitle: "Evening News",
		Genres: []string{"Talk"}, Season: 1, Episode: 6, EpisodeAirDate: airDate,
	}
	schedule := map[string][]core.EpisodeNumber{
		"2026-12-07": {{Season: 1, Episode: 4}},
		"2026-12-08": {{Season: 1, Episode: 5}, {Season: 1, Episode: 6}},
		"2026-12-09": {{Season: 1, Episode: 7}},
	}
	s := New(&identityTestIndexer{}, fakeHealth{}, nil, testCfg(), Options{
		BroadcastEpisodes: func(context.Context, core.SearchRequest) map[string][]core.EpisodeNumber {
			return schedule
		},
	})
	for _, tc := range []struct {
		name, reason string
	}{
		{"Evening.News.2026.12.07.1080p", releaseparse.ReasonAirDateMismatch},
		{"Evening.News.2026.12.09.1080p", releaseparse.ReasonAirDateMismatch},
		{"Evening.News.S01E05.2026.12.08.1080p", releaseparse.ReasonAirDateMismatch},
		{"Evening.News.S01E06.2026.12.08.1080p", ""},
		{"Evening.News.S01E06.2026.12.09.1080p", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rel := withParsed(core.Release{Name: tc.name, Protocol: core.ProtocolUsenet})
			req := s.withBroadcastEpisodes(t.Context(), searchRequestFor(title), []core.Release{rel})
			if got := rejectIdentity(rel, title, req, "en-US"); got != tc.reason {
				t.Fatalf("rejection = %q, want %q", got, tc.reason)
			}
		})
	}
}

// Episodes that one poster uploads on one day are nearly alike in size. What Ether
// has found out about one of them says nothing about the others, nor about another
// film, and marks that an older version stored for all of them count for none.
func TestBadUploadDoesNotShutOutItsNeighbours(t *testing.T) {
	ctx, now := t.Context(), time.Date(2026, 11, 19, 15, 0, 0, 0, time.UTC)
	post := func(id, name string) core.Release {
		return core.Release{ID: id, GUID: id, Name: name, Info: releaseparse.Parse(name), Protocol: core.ProtocolUsenet,
			Size: 2 << 30, Poster: "bot@usenet.example", UsenetDate: now.Add(-time.Hour)}
	}
	dead := post("dead", "Boundary.Bay.S01E01.1080p.WEB-DL.H264-GRP")
	pack := post("pack", "Boundary.Bay.S01.1080p.WEB-DL.H264-GRP")
	unnamed := post("unnamed", "Boundary.Bay.1080p.WEB-DL.H264-GRP")
	same := post("same", "boundary bay S01E01 1080p WEB-DL h264-GRP-xpost") // the same upload, seen by another indexer
	neighbours := []core.Release{
		post("next", "Boundary.Bay.S01E02.1080p.WEB-DL.H264-GRP"),
		post("special", "Boundary.Bay.S01E01E02.1080p.WEB-DL.H264-GRP"),
		post("film", "The.Signal.1999.1080p.WEB-DL.H264-GRP"),
		post("pack2", "Boundary.Bay.S02.1080p.WEB-DL.H264-GRP"),
		post("unnamed2", "Boundary.Bay.1080p.WEB-DL.H264-GRP2"),
	}
	for _, tc := range []struct {
		name string
		bad  core.Release
		old  bool // marked by an older version
		same bool // the other indexer's copy is shut out as well
	}{
		{name: "episode", bad: dead, same: true},
		{name: "season pack", bad: pack},
		{name: "no episode in the name", bad: unnamed},
		{name: "marked before the update", bad: dead, old: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openResolverTestDB(t)
			opts := Options{Now: func() time.Time { return now }}
			s := New(nil, nil, db, testCfg(), opts)
			if tc.old {
				rough := tc.bad.PreFetchContentID()
				for _, q := range []string{
					`INSERT INTO resolver_content_links(release_id, content_id, prefetch_id, updated_at) VALUES (?, '', ?, ?)`,
					`INSERT INTO resolver_bad(release_id, reason, content_id, created_at, updated_at) VALUES (?, 'missing', ?, 1, ?)`,
				} {
					if _, err := db.Exec(q, tc.bad.ID, rough, now.Unix()); err != nil {
						t.Fatal(err)
					}
				}
				for _, r := range neighbours { // each had such a link of its own
					if _, err := db.Exec(`INSERT INTO resolver_content_links(release_id, content_id, prefetch_id, updated_at) VALUES (?, '', ?, ?)`, r.ID, rough, now.Unix()); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := db.Exec(`INSERT INTO resolver_failed_grabs(content_id, reason, updated_at) VALUES (?, 'missing', ?)`, rough, now.Unix()); err != nil {
					t.Fatal(err)
				}
			} else {
				bad, keys := s.learnReleaseContent(ctx, 0, tc.bad, sampleNZBXML(tc.bad.Poster, tc.bad.UsenetDate.Unix(), "gone@usenet.example"))
				s.recordFailedValidation(ctx, bad, validation{rel: bad, err: core.ErrArticleMissing, extraContentKeys: keys, healthChecked: true})
				if err := s.MarkBad(ctx, bad.ID, "missing"); err != nil {
					t.Fatal(err)
				}
				if err := s.flushBookkeeping(ctx); err != nil {
					t.Fatal(err)
				}
			}
			_ = s.Close()
			s = New(nil, nil, db, testCfg(), opts)
			defer s.Close()
			if !s.isBadRelease(tc.bad) {
				t.Error("the dead copy itself is not marked")
			}
			if s.isBadRelease(same) != tc.same || s.recentlyFailedRelease(same) != tc.same {
				t.Errorf("the same upload at another indexer: shut out %v, want %v", !tc.same, tc.same)
			}
			for _, r := range neighbours {
				blocked, err := s.ReleaseBlocked(ctx, r.ID)
				if err != nil {
					t.Fatal(err)
				}
				if blocked || s.isBadRelease(r) || s.recentlyFailedRelease(r) || s.recentlyVerifiedKeys(ctx, s.allVerificationKeys(r)) {
					t.Errorf("%s is shut out", r.Name)
				}
			}
		})
	}
}
