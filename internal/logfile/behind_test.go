package logfile

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// stillDisk takes nothing until it is let go.
type stillDisk struct {
	mu   sync.Mutex
	gate chan struct{}
	buf  bytes.Buffer
}

func (d *stillDisk) Write(p []byte) (int, error) {
	<-d.gate
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.buf.Write(p)
}

func (d *stillDisk) text() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.buf.String()
}

func TestBehindNobodyWaitsForADiskThatStandsStill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk := &stillDisk{gate: make(chan struct{})}
		file := NewBehind(disk)
		var console bytes.Buffer
		log := slog.New(slog.NewTextHandler(Tee(&console, file), nil))
		start := time.Now()
		for i := range 40 {
			log.Info("viewer", "n", i)
		}
		if waited := time.Since(start); waited > behindPatience {
			t.Fatalf("40 viewers waited %s for the log file", waited)
		}
		time.Sleep(20 * time.Second)
		if disk.text() != "" {
			t.Fatal("the disk took something while it stood still")
		}
		close(disk.gate)
		file.Flush(flushWait)
		if got := disk.text(); got != console.String() || strings.Count(got, "\n") != 40 {
			t.Fatalf("file and console differ:\n%s\n--\n%s", got, console.String())
		}
	})
}

func TestBehindWritesAtOnceOnADiskThatAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk := &stillDisk{gate: make(chan struct{})}
		close(disk.gate)
		file := NewBehind(disk)
		var want strings.Builder
		for i := range 100 {
			line := fmt.Sprintf("line %d\n", i)
			want.WriteString(line)
			if _, err := file.Write([]byte(line)); err != nil {
				t.Fatal(err)
			}
			// Without a flush: a process that dies here leaves this line.
			if got := disk.text(); got != want.String() {
				t.Fatalf("after line %d the file holds %q", i, got)
			}
		}
	})
}

func TestBehindDropsAndCountsWhatDoesNotFit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk := &stillDisk{gate: make(chan struct{})}
		file := NewBehind(disk)
		fmt.Fprint(file, "first\n") // the disk stands still in this one
		big := strings.Repeat("x", behindMaxBytes/4-1) + "\n"
		for range 6 {
			fmt.Fprint(file, big)
		}
		fmt.Fprint(file, "small\n") // fits, but came after the gap
		if held := len(file.queue); held > behindMaxBytes {
			t.Fatalf("%d bytes wait, over %d", held, behindMaxBytes)
		}
		close(disk.gate)
		file.Flush(flushWait)
		fmt.Fprint(file, "after\n")
		got := disk.text()
		if !strings.HasPrefix(got, "first\n"+strings.Repeat(big, 4)+"time=") || !strings.HasSuffix(got, " lines=3\nafter\n") || strings.Contains(got, "small") {
			t.Fatalf("wrong end: %q", got[len(got)-min(300, len(got)):])
		}
		if cap(file.queue) > behindKeepBytes || cap(file.spare) > behindKeepBytes {
			t.Fatalf("kept %d and %d bytes for nothing", cap(file.queue), cap(file.spare))
		}
	})
}

func TestBehindWritesALineLargerThanTheQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk := &stillDisk{gate: make(chan struct{})}
		close(disk.gate)
		file := NewBehind(disk)
		long := strings.Repeat("x", behindMaxBytes) + "\n"
		for _, line := range []string{"before\n", long, "after\n"} {
			fmt.Fprint(file, line)
			file.Flush(flushWait)
		}
		if got := disk.text(); got != "before\n"+long+"after\n" {
			t.Fatalf("the file holds %d bytes, ending in %q", len(got), got[len(got)-min(40, len(got)):])
		}
	})
}

func TestBehindFlushGivesUpOnADiskThatStandsStill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk := &stillDisk{gate: make(chan struct{})}
		file := NewBehind(disk)
		fmt.Fprint(file, "line\n")
		start := time.Now()
		file.Flush(flushWait)
		if waited := time.Since(start); waited != flushWait {
			t.Fatalf("the end waited %s", waited)
		}
		close(disk.gate)
	})
}

func TestBehindKeepsEveryLineOfManyWritersAcrossRotations(t *testing.T) {
	const writers, each = 8, 300
	dir := t.TempDir()
	w, err := Open(filepath.Join(dir, MainLogName), 16<<10, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	file := NewBehind(w)
	log := slog.New(slog.NewTextHandler(file, nil))
	var wg sync.WaitGroup
	for g := range writers {
		wg.Go(func() {
			for i := range each {
				log.Info("line", "writer", g, "n", i, "end", "yes")
			}
		})
	}
	wg.Wait()
	file.Flush(time.Minute)
	next := make([]int, writers)
	for _, path := range Files(dir) {
		text, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(text)) {
			var g, n int
			_, rest, _ := strings.Cut(line, "msg=line ")
			if _, err := fmt.Sscanf(rest, "writer=%d n=%d end=yes\n", &g, &n); err != nil || next[g] != n {
				t.Fatalf("%s: line %q, want number %d (%v)", filepath.Base(path), line, next[g], err)
			}
			next[g]++
		}
	}
	for g, n := range next {
		if n != each {
			t.Fatalf("writer %d has %d lines, want %d", g, n, each)
		}
	}
}
