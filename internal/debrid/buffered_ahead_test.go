package debrid

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/segcache"
)

// countedDisk counts how often it is asked whether a block is on disk.
type countedDisk struct {
	*segcache.Cache
	checks atomic.Int64
}

func (c *countedDisk) Has(id string, seg int) bool {
	c.checks.Add(1)
	return c.Cache.Has(id, seg)
}

// A film that is wholly in the cache is counted from the cache's index. Asking
// the disk about each block held up reads, Stop and every viewer's pages.
func TestBufferedAheadOfACachedFilmAsksNoDisk(t *testing.T) {
	const blocks = 200
	r := newEngineRig(t, blocks*testBlock, -1)
	dir := t.TempDir()
	film, err := segcache.Open(dir, 1<<30, r.svc.log)
	if err != nil {
		t.Fatal(err)
	}
	first := newFixtureEngine(r.svc, EngineOptions{Inner: r.inner, Cache: film, HedgeDelay: -1, BlockSize: testBlock, Logger: r.svc.log})
	src, err := first.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, src)
	src.Close()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := film.Close(); err != nil {
		t.Fatal(err)
	}

	film, err = segcache.Open(dir, 1<<30, r.svc.log) // Ether starts again
	if err != nil {
		t.Fatal(err)
	}
	defer film.Close()
	if err := film.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	disk := &countedDisk{Cache: film}
	again := newFixtureEngine(r.svc, EngineOptions{Inner: r.inner, Cache: disk, HedgeDelay: -1, BlockSize: testBlock, Logger: r.svc.log})
	defer again.Close()
	src, err = again.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	source := src.(*httpSource)
	source.mu.Lock()
	source.last = 0 // the first block was read
	source.mu.Unlock()
	checks := disk.checks.Load()
	if got, want := source.BufferedAhead(), int64(blocks-1)*testBlock; got != want {
		t.Errorf("buffered ahead = %d, want %d", got, want)
	}
	if n := disk.checks.Load() - checks; n != 0 {
		t.Errorf("asked the disk about %d blocks, want 0", n)
	}
}

// lockedDisk needs the locks of the file and of its source to answer, like a
// slow disk that others wait behind. A caller that holds one never gets it.
type lockedDisk struct {
	*memCache
	source atomic.Pointer[httpSource]
	checks atomic.Int64
	held   atomic.Int64
}

func (c *lockedDisk) Has(id string, seg int) bool {
	if s := c.source.Load(); s != nil && c.held.Load() == 0 {
		c.checks.Add(1)
		for _, mu := range []*sync.Mutex{&s.f.bmu, &s.mu} {
			for tries := 0; !mu.TryLock(); tries++ {
				if tries == 2000 {
					c.held.Add(1)
					return c.memCache.Has(id, seg)
				}
				time.Sleep(time.Millisecond)
			}
			mu.Unlock()
		}
	}
	return c.memCache.Has(id, seg)
}

// Reading, seeking, reading ahead and preparing never keep the file's other
// readers waiting while the disk is asked about a block.
func TestDiskChecksLeaveTheFileUnlocked(t *testing.T) {
	r := newEngineRig(t, 120*testBlock, -1)
	disk := &lockedDisk{memCache: newMemCache()}
	eng := newFixtureEngine(r.svc, EngineOptions{Inner: r.inner, Cache: disk, HedgeDelay: -1, BlockSize: testBlock, Logger: r.svc.log})
	defer eng.Close()
	opened, err := eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	src := opened.(*httpSource)
	disk.source.Store(src)
	buf := make([]byte, testBlock)
	read := func(ctx context.Context, block int64) {
		t.Helper()
		if n, err := src.ReadAtContext(ctx, buf, block*testBlock); err != nil || n != len(buf) {
			t.Fatalf("read block %d: %d, %v", block, n, err)
		}
	}
	for block := range int64(6) {
		read(t.Context(), block)
	}
	read(t.Context(), 60) // a seek
	read(t.Context(), 58)
	ctx, done := src.WithDirectRange(t.Context(), 80*testBlock, 40*testBlock)
	for block := int64(80); block < 86; block++ {
		read(ctx, block)
	}
	done()
	if err := eng.Prefetch(t.Context(), r.rel.ID, r.pl, 20*testBlock, 6*testBlock); err != nil {
		t.Fatal(err)
	}
	src.BufferedAhead()
	src.readAheadDialUrgent(src.raCtx)
	if _, err := eng.CheckRelease(t.Context(), r.rel.ID, r.pl); err != nil {
		t.Fatal(err)
	}
	if disk.checks.Load() == 0 || disk.held.Load() != 0 {
		t.Fatalf("after %d disk checks one held a lock", disk.checks.Load())
	}
}
