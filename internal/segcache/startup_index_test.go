package segcache

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWriterDoesNotWaitForSlowIndex(t *testing.T) {
	c := openT(t, t.TempDir(), 1000)
	c.indexMu.Lock()
	defer c.indexMu.Unlock()
	if err := c.MakeFileRoom(0, 0, 100, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPutProceedsWithStartupIndexHeld(t *testing.T) {
	c := openT(t, t.TempDir(), 1000)
	c.SetFilePool(&startupFilePool{})
	c.indexMu.Lock()
	defer c.indexMu.Unlock()

	for _, id := range []string{"first", "second"} {
		if err := c.Put(id, 0, make([]byte, 400)); err != nil {
			t.Fatal(err)
		}
		if !c.Has(id, 0) {
			t.Fatalf("missing segment for %s", id)
		}
	}
	if c.indexed.Load() {
		t.Fatal("startup index unexpectedly finished")
	}
}

func TestStartupAccountingReconcilesBudget(t *testing.T) {
	dir := t.TempDir()
	old := openT(t, dir, 0)
	mustPut(t, old, "pinned", 0, make([]byte, 600))
	mustPut(t, old, "idle", 0, make([]byte, 200))
	older := time.Unix(1, 0)
	if err := os.Chtimes(segPath(old, "idle", 0), older, older); err != nil {
		t.Fatal(err)
	}
	if err := old.Pin("pinned", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	c := openT(t, dir, 1000)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := &startupFilePool{}
	c.SetFilePool(pool)
	if err := c.Put("new", 0, make([]byte, 300)); err != nil {
		t.Fatal(err)
	}
	pool.mu.Lock()
	pool.afterAllocation = cancel // Stop RunAccounting after the first trim.
	pool.mu.Unlock()
	c.RunAccounting(ctx)
	if !c.indexed.Load() {
		t.Fatal("startup indexing did not complete")
	}
	if used, _ := c.Usage(); used != 900 || c.Has("idle", 0) || !c.Has("pinned", 0) || !c.Has("new", 0) {
		t.Fatalf("startup should evict only the idle segment, leaving 900 bytes, got %d", used)
	}
	if err := c.MakeFileRoom(0, 0, 500, nil); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("admission against reconciled pinned bytes returned %v", err)
	}
}

type startupFilePool struct {
	mu              sync.Mutex
	afterAllocation func()
}

func (p *startupFilePool) WithAllocation(_ context.Context, fn func(int64, int64, FileCandidates) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	err := fn(0, 0, nil)
	if p.afterAllocation != nil {
		p.afterAllocation()
	}
	return err
}

func (*startupFilePool) FileUsage() (int64, int64, error) { return 0, 0, nil }

// One folder that can't be read is left out. The rest is counted, and the count
// ends: the console said "reading" for good otherwise.
func TestStartupAccountingLeavesOutAnUnreadableFolder(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("folder permissions don't keep this user out")
	}
	dir := t.TempDir()
	old := openT(t, dir, 0)
	mustPut(t, old, "hidden", 0, make([]byte, 600))
	mustPut(t, old, "readable", 0, make([]byte, 200))
	hidden := filepath.Dir(filepath.Dir(segPath(old, "hidden", 0)))
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if hidden == filepath.Dir(filepath.Dir(segPath(old, "readable", 0))) {
		t.Fatal("both releases are in one folder")
	}
	if err := os.Chmod(hidden, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hidden, 0o700) })
	var log bytes.Buffer
	c, err := Open(dir, 0, slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	if used, _ := c.Usage(); used != 200 || c.AccountingPending() {
		t.Fatalf("counted %d bytes, still reading %v", used, c.AccountingPending())
	}
	if !strings.Contains(log.String(), hidden) {
		t.Fatalf("the log doesn't name the folder: %s", log.String())
	}
	// Without the data folder itself nothing is known, and it is tried again.
	data := filepath.Dir(hidden)
	c2, err := Open(dir, 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if err := os.Chmod(data, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(data, 0o700) })
	if err := c2.Account(t.Context()); err == nil || !c2.AccountingPending() {
		t.Fatalf("without the data folder: %v, still reading %v", err, c2.AccountingPending())
	}
}
