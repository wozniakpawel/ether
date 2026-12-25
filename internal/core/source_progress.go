package core

import (
	"context"
	"sync"
	"sync/atomic"
)

// SourceProgress observes bytes received by a source and bytes delivered to
// its probe. The two counts can describe the same bytes at different layers.
type SourceProgress struct {
	Received func(int)
	Read     func(int)
}

type sourceProgressKey struct{}

func WithSourceProgress(ctx context.Context, progress *SourceProgress) context.Context {
	return context.WithValue(ctx, sourceProgressKey{}, progress)
}

func SourceProgressFrom(ctx context.Context) *SourceProgress {
	p, _ := ctx.Value(sourceProgressKey{}).(*SourceProgress)
	return p
}

func NoteSourceBytesRead(ctx context.Context, n int) {
	if p := SourceProgressFrom(ctx); n > 0 && p != nil && p.Read != nil {
		p.Read(n)
	}
}

// SourceTransfer forwards incoming bytes to the callers currently waiting
// for a shared transfer. A caller with several waiters counts each byte once.
type SourceTransfer struct {
	active    atomic.Bool
	mu        sync.Mutex
	observers map[*SourceProgress]int
}

func (t *SourceTransfer) Watch(ctx context.Context) func() {
	p := SourceProgressFrom(ctx)
	if t == nil || p == nil || p.Received == nil {
		return func() {}
	}
	t.mu.Lock()
	if t.observers == nil {
		t.observers = make(map[*SourceProgress]int)
	}
	t.observers[p]++
	t.active.Store(true)
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		if t.observers[p]--; t.observers[p] == 0 {
			delete(t.observers, p)
		}
		t.active.Store(len(t.observers) > 0)
		t.mu.Unlock()
	}
}

// Watched reports that a caller waits for the transfer.
func (t *SourceTransfer) Watched() bool { return t.active.Load() }

func (t *SourceTransfer) Receive(n int) {
	if n <= 0 || !t.active.Load() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for p := range t.observers {
		p.Received(n)
	}
}
