package catalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// The tail index's life on one node. Every node that serves search runs
// RunTail (not only the cluster leader): each builds its own file from the
// same public export, in its own data directory, so no node depends on
// another's cache.
//
//   - After ready: remove temporary files, open the newest valid index,
//     and retire older versions.
//   - Every hour: when the export has a newer day than the index, build a
//     new version from it, write it under a new name, map it and make it
//     current. The previous version is unmapped and deleted when its last
//     reader is done; a deletion that fails (a virus scanner holding the
//     file on Windows) is retried later and never fails the swap.
//
// A failed build (no export, disk full, mapping refused) keeps the current
// version, records LastError and retries next hour.

// WithTailIndex keeps the long-tail search index in dir (the data
// directory's tmdb-exports). free reports the free bytes of a path; nil
// skips the check.
func WithTailIndex(dir string, free func(string) (int64, error)) Option {
	return func(c *Catalog) {
		c.tail.dir = dir
		c.tail.free = free
		if dir != "" {
			c.tail.loaded = make(chan struct{})
		}
	}
}

// startTailLoad admits a single background load for all search callers.
func (c *Catalog) startTailLoad() <-chan struct{} {
	if c.tail.loaded == nil {
		return nil
	}
	c.tail.loadOnce.Do(func() {
		if !c.beginBackground() {
			close(c.tail.loaded)
			return
		}
		go func() {
			defer c.background.Done()
			defer close(c.tail.loaded)
			start := time.Now()
			c.log.Info("loading saved long-tail search index")
			c.loadNewestTail()
			c.log.Info("loaded saved long-tail search index", "duration", time.Since(start))
		}()
	})
	return c.tail.loaded
}

// RunTail keeps this node's tail index current until ctx ends. Run it on
// every node that serves search; nodes that never search (source roles)
// do not, and report the index as disabled.
func (c *Catalog) RunTail(ctx context.Context) {
	ctx = tmdb.Background(store.WithBackgroundDB(ctx)) // the export job yields to viewers
	if c.tail.dir == "" || c.exports == nil {
		return
	}
	c.tail.enabled.Store(true)
	if loaded := c.startTailLoad(); loaded != nil {
		select {
		case <-ctx.Done():
			return
		case <-loaded:
		}
	}
	if err := os.MkdirAll(c.tail.dir, 0o755); err != nil {
		c.setTailError(err)
		return
	}
	select {
	case <-store.UpgradeSnapshotGone(ctx, c.db):
	case <-ctx.Done():
	}
	for ctx.Err() == nil {
		built := c.tmdbDemand()
		configured := c.TMDBConfigured()
		if err := c.refreshTail(ctx); err != nil && ctx.Err() == nil {
			c.log.Warn("catalog: long-tail index", "err", err)
		}
		c.reapTailFiles()
		interval := time.Hour
		if !configured {
			interval = time.Minute
		}
		// Recheck within a minute when the key or library demand changes.
		due := schedule.New(c.now(), interval)
		for due.Remaining(c.now()) > 0 && c.tmdbDemand() == built && c.TMDBConfigured() == configured {
			if !schedule.Wait(ctx, c.now, min(due.Remaining(c.now()), time.Minute)) {
				return
			}
		}
	}
}

func (c *Catalog) setTailError(err error) {
	c.tail.mu.Lock()
	if err == nil {
		c.tail.lastErr = ""
	} else {
		c.tail.lastErr = err.Error()
	}
	c.tail.mu.Unlock()
}

// loadNewestTail maps the newest valid index file.
func (c *Catalog) loadNewestTail() {
	dir := c.tail.dir
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if isTailTemp(e.Name()) || strings.HasPrefix(e.Name(), ".tail-names-") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	files := tailFiles(dir)
	for i, path := range files {
		t, unmap, err := openTailFileWithChecksum(path, pacedTailChecksum)
		if err != nil {
			c.log.Warn("catalog: long-tail index file rejected", "file", filepath.Base(path), "err", err)
			// A transient mapping/access failure does not make a valid index
			// corrupt. Keep it for a later startup instead of destroying it.
			if errors.Is(err, errTailFile) {
				_ = os.Remove(path)
			}
			c.setTailError(err)
			continue
		}
		c.installTail(c.tailHandle(t, unmap, path))
		for _, older := range files[i+1:] {
			c.retireTailFile(older)
		}
		c.tail.mu.Lock()
		c.tail.path = path
		c.tail.lastErr = ""
		c.tail.mu.Unlock()
		return
	}
}

// tailHandle wraps a mapped version: closing it unmaps the file, then
// deletes it.
func (c *Catalog) tailHandle(t *tailIndex, unmap func() error, path string) *tailHandle {
	return &tailHandle{t: t, close: func() {
		if err := unmap(); err != nil {
			c.log.Warn("catalog: unmap long-tail index", "file", filepath.Base(path), "err", err)
		}
		c.retireTailFile(path)
	}}
}

// retireTailFile deletes an old version, or remembers it for a later try.
func (c *Catalog) retireTailFile(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		c.tail.mu.Lock()
		c.tail.stale = append(c.tail.stale, path)
		c.tail.mu.Unlock()
	}
}

// reapTailFiles retries deleting retired versions.
func (c *Catalog) reapTailFiles() {
	c.tail.mu.Lock()
	stale := c.tail.stale
	c.tail.stale = nil
	c.tail.mu.Unlock()
	for _, p := range stale {
		c.retireTailFile(p)
	}
}

// refreshTail builds a new version when the export or library types change.
func (c *Catalog) refreshTail(ctx context.Context) error {
	demand := c.tmdbDemand()
	if !c.TMDBConfigured() || !demand.any() {
		return nil
	}
	day, err := c.tailExportDay(ctx, demand)
	if err != nil {
		c.setTailError(err)
		return err
	}
	cur, release := c.acquireTail()
	// A same-day change in which types have a library leaves the index
	// the right age but the wrong content, so the types it was built from
	// count as well as its day.
	stale := cur == nil || cur.day.Before(day) || c.tailTypes(ctx) != demandTypes(demand)
	release()
	if stale {
		if err := c.buildTail(ctx); err != nil {
			c.setTailError(err)
			return err
		}
	}

	return nil
}

// demandTypes names a demand as stored beside the tail index.
func demandTypes(d TMDBDemand) string {
	switch {
	case d.Movies && d.Shows:
		return "movie,show"
	case d.Movies:
		return "movie"
	case d.Shows:
		return "show"
	}
	return ""
}

// tailTypesKey records which types the current tail file was built from, as
// "types@file": the file name ties the record to the file this node holds.
const tailTypesKey = "tail_types"

// tailTypes is the types the installed tail file was built from. A file
// with no record was built before types were recorded, from both.
func (c *Catalog) tailTypes(ctx context.Context) string {
	c.tail.mu.Lock()
	path := c.tail.path
	c.tail.mu.Unlock()
	if types, file, ok := strings.Cut(c.getMeta(ctx, tailTypesKey), "@"); ok && file == filepath.Base(path) {
		return types
	}
	return "movie,show"
}

// tailNamesBuiltKey keeps the existing per-type completion stamp, now
// advanced when the export names and stored metadata are installed.
func tailNamesBuiltKey(tv bool) string { return "tail_names_walked_" + demandKey(tv) }

// tailExportDay is the day of the newest export available for a type with
// a library.
func (c *Catalog) tailExportDay(ctx context.Context, demand TMDBDemand) (time.Time, error) {
	kind := tmdb.ExportMovies
	if !demand.Movies {
		kind = tmdb.ExportTV
	}
	info, err := c.exports.Each(ctx, kind, func(tmdb.ExportRow) error { return errStopExport })
	if err != nil && !errors.Is(err, errStopExport) {
		return time.Time{}, err
	}
	return info.Day, nil
}

var errStopExport = errors.New("stop")

// tailBuildMargin is the free space a build needs beyond two versions.
const tailBuildMargin = 64 << 20

// buildTail builds, writes, maps and installs a new index version.
func (c *Catalog) buildTail(ctx context.Context) error {
	if !c.tail.building.CompareAndSwap(false, true) {
		return nil
	}
	defer c.tail.building.Store(false)
	dir := c.tail.dir
	if c.tail.free != nil {
		need := int64(tailBuildMargin) + 160<<20 // a full-export version
		if cur, release := c.acquireTail(); cur != nil {
			need = tailBuildMargin + cur.bytes()
			release()
		}
		if free, err := c.tail.free(dir); err == nil && free < need {
			return fmt.Errorf("not enough disk space for the long-tail index: %d MB free, %d MB needed", free>>20, need>>20)
		}
	}
	started := time.Now()
	names, err := loadTailNames(filepath.Join(dir, tailNamesFile))
	if err != nil {
		c.log.Warn("catalog: tail names unreadable", "err", err)
		names = nil
	}
	cfg := c.config()
	b := &tailBuilder{}
	demand := c.tmdbDemand()
	for _, tv := range []bool{false, true} {
		if !demand.of(tv) {
			continue
		}
		for _, kind := range exportKinds(tv, cfg) {
			info, err := c.exports.EachNamed(ctx, kind, func(row tmdb.ExportRow, name string) error {
				b.add(tv, row, name)
				return nil
			})
			if err != nil {
				if kind == tmdb.ExportAdultMovies || kind == tmdb.ExportAdultTV {
					continue
				}
				return err
			}
			if b.day.IsZero() && (kind == tmdb.ExportMovies || kind == tmdb.ExportTV) {
				b.day = info.Day
			}
		}
	}
	names, err = c.overlayStoredTailNames(ctx, names, demand)
	if err != nil {
		return err
	}
	day := b.day
	seq := 1
	for _, p := range tailFiles(dir) {
		if strings.HasPrefix(filepath.Base(p), "tail-"+day.UTC().Format("2006-01-02")+"-") {
			var n int
			fmt.Sscanf(filepath.Base(p)[len("tail-2006-01-02-"):], "%03d", &n)
			seq = max(seq, n+1)
		}
	}
	w, err := newTailFileWriter(dir)
	if err != nil {
		return fmt.Errorf("write long-tail index: %w", err)
	}
	n, err := b.write(names, w)
	b = nil
	if err != nil {
		w.abort()
		return fmt.Errorf("write long-tail index: %w", err)
	}
	path, err := w.finish(day, n, seq)
	if err != nil {
		return fmt.Errorf("write long-tail index: %w", err)
	}
	runtime.GC() // the build's heap goes before the mapped version arrives
	mapped, unmap, err := openTailFile(path)
	if err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("map long-tail index: %w", err)
	}
	c.installTail(c.tailHandle(mapped, unmap, path))
	builtAt := c.now()
	c.tail.mu.Lock()
	c.tail.builtAt, c.tail.lastErr, c.tail.path = builtAt, "", path
	c.tail.mu.Unlock()
	meta := []any{tailTypesKey, demandTypes(demand) + "@" + filepath.Base(path)}
	for _, tv := range []bool{false, true} {
		if demand.of(tv) {
			meta = append(meta, tailNamesBuiltKey(tv), builtAt.UTC().Format(time.RFC3339))
		}
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES `+valueRows(len(meta)/2, 2)+` ON CONFLICT(k) DO UPDATE SET v=excluded.v`, meta...); err != nil {
		c.log.Warn("catalog: record long-tail index build", "err", err)
	}
	c.log.Info("catalog: long-tail index built", "day", mapped.day.Format("2006-01-02"), "titles", mapped.len(),
		"bytes", mapped.bytes(), "names", names.len(), "took", time.Since(started).Round(time.Millisecond))
	return nil
}
