// Package reqmemo memoizes point reads for the length of one read request.
//
// A list page builds each item with the same helpers, and several of them
// read the same row (a viewer's track rules, a server setting, a title's
// resume record) once per item, or several times per item. The app attaches
// a memo to every GET and HEAD request; a helper that reads through Do asks
// the database once per key per request. Without a memo (a background job,
// a write request) Do just loads.
//
// A memo lives as long as the response it serves and never expires on a
// clock: every read of one response sees the same value. A response that
// turns into a stream (an event stream or a socket: the handler flushes or
// takes over the connection, see Writer) ends its memo at that moment, so
// what it reads while it runs is read fresh, and so does the end of the
// response (End) for work it left running. A handler that waits and reads
// again inside one response (a poll loop) reads through Detach.
package reqmemo

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/frontend/kit/homeepoch"
)

type entry struct {
	v any
}

type memoKey struct{}
type pageSnapshotKey struct{}

// WithPageSnapshot marks a bounded page render: its concurrent painters share
// one load of a key (Snapshot), and helpers that read differently for a page
// (PageSnapshot) do so.
func WithPageSnapshot(ctx context.Context) context.Context {
	if !Active(ctx) {
		ctx = With(ctx)
	}
	return context.WithValue(ctx, pageSnapshotKey{}, true)
}

// PageSnapshot reports whether ctx is rendering a bounded page.
func PageSnapshot(ctx context.Context) bool {
	on, _ := ctx.Value(pageSnapshotKey{}).(bool)
	return on
}

type memo struct {
	mu      sync.Mutex
	m       map[string]entry
	flights map[string]*flight
	// epoch is the home-work epoch when the memo opened. Every value it
	// holds was read at or after it.
	epoch uint64
	// ended is set when the response became a stream: from then on every
	// read loads.
	ended bool
}

// flight is a load in progress. Concurrent painters of one response that
// ask for the same key wait for it instead of reading the row again.
type flight struct {
	done chan struct{}
	v    any
	ok   bool
}

// With attaches an empty memo to ctx.
func With(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, memoKey{}, &memo{m: map[string]entry{}, epoch: homeepoch.Current()})
}

// Epoch returns the home-work epoch the memo on ctx opened under. A page
// built from memoized reads is built under that epoch, not a later one
// reached while it was assembling.
func Epoch(ctx context.Context) (uint64, bool) {
	m := fromContext(ctx)
	if m == nil {
		return 0, false
	}
	return m.epoch, true
}

func fromContext(ctx context.Context) *memo {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(memoKey{}).(*memo)
	return m
}

// Detach returns ctx without its memo, for a loop inside one response that
// waits for something to change and reads it again. A memo attached later
// (With) is a new, empty one.
func Detach(ctx context.Context) context.Context {
	if fromContext(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, memoKey{}, (*memo)(nil))
}

// End ends the memo of ctx when its response is complete: work the response
// left running in the background (with its context) reads fresh from then
// on.
func End(ctx context.Context) {
	if m := fromContext(ctx); m != nil {
		m.end()
	}
}

// end drops every value and stops m remembering: the response it served is
// now a stream.
func (m *memo) end() {
	m.mu.Lock()
	m.ended = true
	clear(m.m)
	clear(m.flights)
	m.mu.Unlock()
}

// Active reports whether ctx carries a memo: a read request.
func Active(ctx context.Context) bool {
	m := fromContext(ctx)
	return m != nil
}

// Lookup returns a fresh value without loading a missing entry.
func Lookup[T any](ctx context.Context, key string) (T, bool) {
	var zero T
	m := fromContext(ctx)
	if m == nil {
		return zero, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.m[key]; ok {
		return e.v.(T), true
	}
	return zero, false
}

// Do returns the memoized value for key, or loads, remembers and returns it.
// Concurrent callers, and a page render's Snapshot, share one load. A failed
// load is not remembered. Callers must not change a returned value
// that other callers share (copy slices and maps before changing them).
func Do[T any](ctx context.Context, key string, load func() (T, error)) (T, error) {
	m := fromContext(ctx)
	if m == nil {
		return load()
	}
	m.mu.Lock()
	if m.ended {
		m.mu.Unlock()
		return load()
	}
	if e, ok := m.m[key]; ok {
		m.mu.Unlock()
		return e.v.(T), nil
	}
	if e, ok := m.m[key+snapshotSuffix]; ok {
		// A page render of this response read (or is reading) the key.
		m.mu.Unlock()
		if v, err := e.v.(func() (T, error))(); err == nil {
			return v, nil
		}
		return load()
	}
	if f := m.flights[key]; f != nil {
		m.mu.Unlock()
		select {
		case <-f.done:
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		}
		if f.ok {
			return f.v.(T), nil
		}
		// The shared load failed; this caller reads for itself, as it
		// would have without company.
		return load()
	}
	f := &flight{done: make(chan struct{})}
	if m.flights == nil {
		m.flights = map[string]*flight{}
	}
	m.flights[key] = f
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if m.flights[key] == f {
			delete(m.flights, key)
		}
		m.mu.Unlock()
		close(f.done)
	}()
	v, err := load()
	if err != nil {
		return v, err
	}
	f.v, f.ok = v, true
	m.mu.Lock()
	if m.flights[key] == f && !m.ended && len(m.m) < 16384 {
		m.m[key] = entry{v: v}
	}
	m.mu.Unlock()
	return v, nil
}

// Snapshot shares an in-flight load and its result across concurrent painters
// of a bounded response. The load can use other keys in the same memo.
func Snapshot[T any](ctx context.Context, key string, load func() (T, error)) (T, error) {
	m := fromContext(ctx)
	if m == nil || !PageSnapshot(ctx) {
		return Do(ctx, key, load)
	}
	snapshotKey := key + snapshotSuffix
	m.mu.Lock()
	if m.ended {
		m.mu.Unlock()
		return load()
	}
	var once func() (T, error)
	if cached, ok := m.m[snapshotKey]; ok {
		once = cached.v.(func() (T, error))
	} else if e, ok := m.m[key]; ok {
		// The response already read this key outside the page render.
		m.mu.Unlock()
		return e.v.(T), nil
	} else if f := m.flights[key]; f != nil {
		// A point read of the key is in flight under its caller's context;
		// if it fails, this render makes its own attempt.
		m.mu.Unlock()
		select {
		case <-f.done:
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		}
		if f.ok {
			return f.v.(T), nil
		}
		return load()
	} else {
		once = sync.OnceValues(load)
		if len(m.m) < 16384 {
			m.m[snapshotKey] = entry{v: once}
		}
	}
	m.mu.Unlock()
	v, err := once()
	if err != nil && ctx.Err() == nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		// The one who read it first had less time. That says nothing about the value.
		Forget(ctx, key)
		return Do(ctx, key, load)
	}
	return v, err
}

// snapshotSuffix keys a page render's shared load. Do and Snapshot each reuse
// the other's value, so one response reads a key once.
const snapshotSuffix = ":snapshot"

// ForgetSnapshot drops the point read and the coalesced page read for key.
func ForgetSnapshot(ctx context.Context, key string) { Forget(ctx, key) }

// Forget drops key and a page render's read of it, for a request that writes
// what it read.
func Forget(ctx context.Context, key string) {
	if m := fromContext(ctx); m != nil {
		m.mu.Lock()
		delete(m.m, key)
		delete(m.m, key+snapshotSuffix)
		// A load started before the write must not answer later readers.
		delete(m.flights, key)
		m.mu.Unlock()
	}
}

// ForgetPrefix drops every key starting with prefix.
func ForgetPrefix(ctx context.Context, prefix string) {
	if m := fromContext(ctx); m != nil {
		m.mu.Lock()
		for k := range m.m {
			if strings.HasPrefix(k, prefix) {
				delete(m.m, k)
			}
		}
		for k := range m.flights {
			if strings.HasPrefix(k, prefix) {
				delete(m.flights, k)
			}
		}
		m.mu.Unlock()
	}
}

// Writer returns w for a request whose context carries a memo: a handler
// that flushes it or takes over its connection turns the response into a
// stream, and the memo ends before the first byte goes out. Without a memo w
// is returned as it is.
func Writer(ctx context.Context, w http.ResponseWriter) http.ResponseWriter {
	m := fromContext(ctx)
	if m == nil {
		return w
	}
	return &streamWriter{ResponseWriter: w, m: m}
}

type streamWriter struct {
	http.ResponseWriter
	m *memo
}

// Unwrap lets http.ResponseController reach the writer below.
func (w *streamWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *streamWriter) Flush() {
	w.m.end()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
		return
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *streamWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.m.end()
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

// ReadFrom keeps the connection's own copy path (sendfile) for file bodies.
func (w *streamWriter) ReadFrom(r io.Reader) (int64, error) {
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(writerOnly{w.ResponseWriter}, r)
}

func (w *streamWriter) Push(target string, opts *http.PushOptions) error {
	if p, ok := w.ResponseWriter.(http.Pusher); ok {
		return p.Push(target, opts)
	}
	return errors.ErrUnsupported
}

// writerOnly hides ReadFrom so io.Copy does not call back into it.
type writerOnly struct{ io.Writer }
