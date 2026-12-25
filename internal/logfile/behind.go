package logfile

import (
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// behindMaxBytes is what may wait for a disk that does not answer: some
	// thousand lines.
	behindMaxBytes = 1 << 20
	// behindKeepBytes is the buffer kept between two lines.
	behindKeepBytes = 64 << 10
	// behindPatience is how long a line waits for a disk that answers, so
	// that a process which ends at once still leaves its last lines.
	behindPatience = 10 * time.Millisecond
	flushWait      = 2 * time.Second
)

// Behind writes to w without making the callers wait for it. Every line of
// the server goes through one handler, so a log file on a disk that stands
// still would stop everybody who logs. Lines keep their order. What does not
// fit in the queue is dropped, and a line in the log says how much.
type Behind struct {
	w io.Writer

	mu      sync.Mutex
	queue   []byte
	spare   []byte
	dropped int
	// written is closed once everything queued was handed to w; nil when
	// nothing waits.
	written chan struct{}
}

func NewBehind(w io.Writer) *Behind { return &Behind{w: w} }

func (b *Behind) Write(p []byte) (int, error) {
	b.mu.Lock()
	// Nothing overtakes a dropped line: the log then names the gap in its place.
	// Only a line behind others is dropped, so drain is running and names it.
	if b.dropped > 0 || len(b.queue) > 0 && len(b.queue)+len(p) > behindMaxBytes {
		b.dropped++
		b.mu.Unlock()
		return len(p), nil
	}
	b.queue = append(b.queue, p...)
	if b.written != nil {
		b.mu.Unlock()
		return len(p), nil
	}
	written := make(chan struct{})
	b.written = written
	b.mu.Unlock()
	go b.drain()
	waitWritten(written, behindPatience)
	return len(p), nil
}

func (b *Behind) drain() {
	for {
		b.mu.Lock()
		if len(b.queue) == 0 && b.dropped == 0 {
			close(b.written)
			b.written = nil
			b.mu.Unlock()
			return
		}
		lines, dropped := b.queue, b.dropped
		b.queue, b.spare, b.dropped = b.spare, nil, 0
		b.mu.Unlock()
		if len(lines) > 0 {
			_, _ = b.w.Write(lines)
		}
		if dropped > 0 {
			slog.New(slog.NewTextHandler(b.w, nil)).Warn("log lines dropped: the disk of the log file did not answer", "lines", dropped)
		}
		if cap(lines) <= behindKeepBytes {
			b.mu.Lock()
			b.spare = lines[:0]
			b.mu.Unlock()
		}
	}
}

// Flush waits until what is queued is written, at most for the time given.
func (b *Behind) Flush(limit time.Duration) {
	b.mu.Lock()
	written := b.written
	b.mu.Unlock()
	if written != nil {
		waitWritten(written, limit)
	}
}

func waitWritten(written <-chan struct{}, limit time.Duration) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-written:
	case <-timer.C:
	}
}

var serverLog atomic.Pointer[Behind]

// SetServerLog names the log that Flush writes out.
func SetServerLog(b *Behind) { serverLog.Store(b) }

// Flush writes out the server's log before the process ends or somebody reads
// the file. A disk that does not answer holds it up for two seconds.
func Flush() {
	if b := serverLog.Load(); b != nil {
		b.Flush(flushWait)
	}
}
