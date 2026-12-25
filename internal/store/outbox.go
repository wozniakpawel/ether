package store

import (
	"cmp"
	"container/list"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/perftrace"
)

// Outbox defaults.
const (
	DefaultOutboxCap     = 10000
	DefaultOutboxTimeout = 2 * time.Second
	defaultOutboxMin     = time.Second
	defaultOutboxMax     = 30 * time.Second
)

// OutboxOptions configure an Outbox. Apply is required.
type OutboxOptions[K comparable, V any] struct {
	// Name identifies the outbox in logs and status ("watch progress").
	Name string
	// SQLiteDB enables admission before Apply can check out a connection.
	// For a queue that takes an ordering lock before calling another outbox,
	// set this on the inner database-writing outbox.
	SQLiteDB   *sql.DB
	writeSlots chan struct{}
	// Apply performs one write. It must be safe to run again for the same
	// key (a write whose outcome was lost to a timeout is retried).
	Apply func(ctx context.Context, key K, v V) error
	// Merge combines a queued value with a newer one for the same key;
	// nil keeps only the newer value.
	Merge func(old, new V) V
	// MergeWithDiscard replaces Merge when coalescing transfers ownership.
	// It returns the value to keep and the value to pass to Discard.
	MergeWithDiscard func(old, new V) (keep, discard V)
	// Discard settles an evicted, merged-away or definitively rejected
	// queued value after any active replay for the entry has finished.
	// err is the replay rejection, or nil for eviction or coalescing.
	Discard func(v V, err error)
	// MergeByValue lets values with their own ordering retry even when a
	// later Write call already finished. Apply must reject obsolete values.
	MergeByValue bool
	// Cap bounds the number of queued keys (DefaultOutboxCap); when full
	// the oldest key is dropped.
	Cap int
	// Timeout bounds every write attempt (DefaultOutboxTimeout), so a
	// caller never waits on an outage longer than this.
	Timeout time.Duration
	// MinBackoff / MaxBackoff space retries while the database is
	// unreachable (1s doubling to 30s).
	MinBackoff, MaxBackoff time.Duration
	// FlushInterval lets a healthy asynchronous queue collect writes before
	// replay. Zero replays immediately. Retries and Close use their own timing.
	FlushInterval time.Duration
	// Availability is shared with the node's other outboxes and the
	// cluster heartbeat; nil gives this outbox a private tracker.
	Availability *Availability
	Logger       *slog.Logger
	// Retry recognises additional transient failures specific to Apply.
	Retry func(error) bool
}

// Outbox makes deferrable writes survive a database outage. A write goes
// straight to the database while it is reachable. When the database cannot
// be reached (an error IsUnavailable, or the attempt outlives Timeout) the
// write is kept in memory instead — only the latest value per key, merged
// with Merge — and replayed oldest key first, with backoff, once the
// database answers again. While the database is known to be down new
// writes are queued without being attempted, so callers (HTTP handlers)
// return at once.
//
// Errors that are not outages (a constraint violation, a bug) are returned
// to the caller from Write, or logged and dropped during a replay.
type Outbox[K comparable, V any] struct {
	o     OutboxOptions[K, V]
	avail *Availability
	log   *slog.Logger

	mu       sync.Mutex
	order    *list.List // of *outboxEntry[K, V], oldest first
	entries  map[K]*list.Element
	dropped  int64
	rejected int64
	lastErr  string
	closed   bool
	seq      uint64 // orders Write calls
	direct   map[K]*outboxDirect
	idle     []chan struct{}       // closed when the queue empties
	settled  map[K][]chan struct{} // closed when the key leaves the queue

	kick      chan struct{}
	stop      chan struct{}
	abort     chan struct{}
	done      chan struct{}
	closeDone chan struct{}
	closeErr  error
}

// SQLite writers can hold a pool connection while waiting at the write gate.
// Queue outbox attempts here first, inside their existing write timeout.
var sqliteOutboxWriters = make(chan struct{}, 4)

type outboxSlotKey struct{}

func (ob *Outbox[K, V]) apply(ctx context.Context, key K, v V) error {
	slots := ob.o.writeSlots
	if slots == nil {
		return ob.o.Apply(ctx, key, v)
	}
	if err := ctx.Err(); err != nil {
		return writerWaitError(err)
	}
	if ctx.Value(outboxSlotKey{}) == slots {
		return ob.o.Apply(ctx, key, v)
	}
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return writerWaitError(ctx.Err())
	}
	defer func() { <-slots }()
	if err := ctx.Err(); err != nil {
		return writerWaitError(err)
	}
	return ob.o.Apply(context.WithValue(ctx, outboxSlotKey{}, slots), key, v)
}

// Track completed writes while older direct attempts can still fail.
type outboxDirect struct {
	count     int
	started   uint64
	committed uint64
}

type outboxWrite[V any] struct {
	seq uint64
	val V
}

type outboxEntry[K comparable, V any] struct {
	key       K
	val       V
	gen       uint64 // bumped on every merge, so a replay never drops a newer value
	seq       uint64 // newest Write merged into val
	queued    time.Time
	applying  bool
	held      bool // deferred by a known outage or a retryable write failure
	discarded []V
	waiting   []outboxWrite[V] // unfolded while ordered direct attempts are outstanding
}

// NewOutbox starts an outbox's replay goroutine; Close stops it.
func NewOutbox[K comparable, V any](o OutboxOptions[K, V]) *Outbox[K, V] {
	if o.writeSlots == nil && o.SQLiteDB != nil && DialectOf(o.SQLiteDB) == SQLite {
		o.writeSlots = sqliteOutboxWriters
	}
	if o.Apply == nil {
		panic("store: outbox needs Apply")
	}
	if o.Cap <= 0 {
		o.Cap = DefaultOutboxCap
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultOutboxTimeout
	}
	if o.MinBackoff <= 0 {
		o.MinBackoff = defaultOutboxMin
	}
	if o.MaxBackoff < o.MinBackoff {
		o.MaxBackoff = max(defaultOutboxMax, o.MinBackoff)
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Availability == nil {
		o.Availability = NewAvailability(nil)
	}
	ob := &Outbox[K, V]{
		o: o, avail: o.Availability, log: o.Logger.With("outbox", o.Name),
		order: list.New(), entries: map[K]*list.Element{}, direct: map[K]*outboxDirect{},
		kick: make(chan struct{}, 1), stop: make(chan struct{}), abort: make(chan struct{}), done: make(chan struct{}), closeDone: make(chan struct{}),
	}
	go ob.loop()
	return ob
}

// Enqueue schedules a write without trying the database on the caller's
// goroutine. It uses the same bounded queue and ordering as Write.
func (ob *Outbox[K, V]) Enqueue(key K, v V) bool {
	ob.mu.Lock()
	if ob.closed {
		ob.mu.Unlock()
		return false
	}
	ob.seq++
	discarded := ob.enqueueLocked(key, v, ob.seq, ob.avail.Down())
	ob.mu.Unlock()
	ob.discard(discarded)
	ob.wake()
	return true
}

// Write applies v for key now, or queues it when the database is
// unreachable. queued reports the latter; err is a non-outage failure of
// an immediate write.
func (ob *Outbox[K, V]) Write(ctx context.Context, key K, v V) (queued bool, err error) {
	ob.mu.Lock()
	ob.seq++
	seq := ob.seq
	_, pending := ob.entries[key]
	closed := ob.closed
	down := !closed && ob.avail.Down()
	if !closed && (pending || down) {
		// Keep per-key order: a value already waiting is replayed first.
		discarded := ob.enqueueLocked(key, v, seq, down)
		ob.mu.Unlock()
		ob.discard(discarded)
		ob.wake()
		return true, nil
	}
	direct := ob.direct[key]
	if direct == nil {
		direct = &outboxDirect{}
		ob.direct[key] = direct
	}
	direct.count++
	direct.started = seq
	ob.mu.Unlock()

	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ob.o.Timeout)
	err = ob.apply(actx, key, v)
	cancel()
	contention := IsDatabaseWriteContention(err)
	unavailable := (IsUnavailable(err) || contention) && !closed
	if ob.avail != nil && !ob.avail.probeOnly {
		if unavailable && !contention {
			ob.avail.Fail(err)
		} else if err == nil {
			ob.avail.OK()
		}
	}
	var discarded []V
	defer func() { ob.discard(discarded) }()
	ob.mu.Lock()
	defer ob.mu.Unlock()
	defer func() {
		direct.count--
		if direct.count == 0 {
			delete(ob.direct, key)
		}
		if el := ob.entries[key]; el != nil {
			if direct.count == 0 {
				discarded = append(discarded, ob.foldLocked(el.Value.(*outboxEntry[K, V]))...)
			}
			ob.wake()
		}
	}()
	if err == nil {
		discarded = ob.commitLocked(key, seq)
		return false, nil
	}
	if !unavailable || ob.closed {
		// After Close (even one that ran while this write was in flight)
		// nothing would replay a queued value: report the failure.
		return false, err
	}
	ob.lastErr = err.Error()
	if !ob.o.MergeByValue && seq < direct.committed {
		if ob.o.Discard != nil {
			discarded = []V{v}
		}
		return true, nil
	}
	discarded = ob.enqueueLocked(key, v, seq, true)
	return true, nil
}

// enqueueLocked holds v until it can be folded in call order.
func (ob *Outbox[K, V]) enqueueLocked(key K, v V, seq uint64, held bool) []V {
	el := ob.entries[key]
	if el != nil {
		e := el.Value.(*outboxEntry[K, V])
		e.held = e.held || held
		return ob.addLocked(e, v, seq)
	}
	var discarded []V
	for ob.order.Len() >= ob.o.Cap {
		front := ob.order.Front()
		e := front.Value.(*outboxEntry[K, V])
		ob.order.Remove(front)
		delete(ob.entries, e.key)
		ob.releaseSettledLocked(e.key)
		if e.seq != 0 {
			discarded = append(discarded, ob.deferDiscardLocked(e, e.val)...)
		}
		for _, w := range e.waiting {
			discarded = append(discarded, ob.deferDiscardLocked(e, w.val)...)
		}
		ob.dropped++
		if ob.dropped == 1 || ob.dropped%1000 == 0 {
			ob.log.Warn("store: outbox full; dropping the oldest held write", "cap", ob.o.Cap, "dropped", ob.dropped)
		}
	}
	e := &outboxEntry[K, V]{key: key, queued: time.Now(), held: held}
	ob.entries[key] = ob.order.PushBack(e)
	return append(discarded, ob.addLocked(e, v, seq)...)
}

func (ob *Outbox[K, V]) addLocked(e *outboxEntry[K, V], v V, seq uint64) []V {
	if ob.direct[e.key] != nil && !ob.o.MergeByValue && (ob.o.Merge != nil || ob.o.MergeWithDiscard != nil) {
		e.waiting = append(e.waiting, outboxWrite[V]{seq: seq, val: v})
		return nil
	}
	return ob.mergeLocked(e, v, seq)
}

func (ob *Outbox[K, V]) foldLocked(e *outboxEntry[K, V]) []V {
	slices.SortFunc(e.waiting, func(a, b outboxWrite[V]) int { return cmp.Compare(a.seq, b.seq) })
	var discarded []V
	for _, w := range e.waiting {
		discarded = append(discarded, ob.mergeLocked(e, w.val, w.seq)...)
	}
	e.waiting = nil
	return discarded
}

// commitLocked makes a successful write supersede older unresolved values.
func (ob *Outbox[K, V]) commitLocked(key K, seq uint64) []V {
	direct := ob.direct[key]
	if direct == nil || ob.o.MergeByValue {
		return nil
	}
	direct.committed = max(direct.committed, seq)
	el := ob.entries[key]
	if el == nil {
		return nil
	}
	e := el.Value.(*outboxEntry[K, V])
	var discarded []V
	e.waiting = slices.DeleteFunc(e.waiting, func(w outboxWrite[V]) bool {
		if w.seq >= seq {
			return false
		}
		discarded = append(discarded, ob.deferDiscardLocked(e, w.val)...)
		return true
	})
	if len(e.waiting) == 0 && e.seq < seq {
		ob.order.Remove(el)
		delete(ob.entries, key)
		ob.releaseSettledLocked(key)
		if e.seq != 0 {
			discarded = append(discarded, ob.deferDiscardLocked(e, e.val)...)
		}
		ob.releaseIdleLocked()
	}
	return discarded
}

func (ob *Outbox[K, V]) mergeLocked(e *outboxEntry[K, V], v V, seq uint64) []V {
	if e.seq == 0 {
		e.val, e.seq = v, seq
		return nil
	}
	old, new := e.val, v
	if seq < e.seq {
		old, new = v, e.val
	}
	var discarded []V
	switch {
	case ob.o.MergeWithDiscard != nil:
		var drop V
		e.val, drop = ob.o.MergeWithDiscard(old, new)
		discarded = ob.deferDiscardLocked(e, drop)
	case ob.o.Merge != nil:
		e.val = ob.o.Merge(old, new)
	case seq >= e.seq:
		e.val = new
		discarded = ob.deferDiscardLocked(e, old)
	default:
		return ob.deferDiscardLocked(e, v)
	}
	e.seq = max(seq, e.seq)
	e.gen++
	return discarded
}

func (ob *Outbox[K, V]) deferDiscardLocked(e *outboxEntry[K, V], v V) []V {
	if ob.o.Discard == nil {
		return nil
	}
	if e.applying {
		e.discarded = append(e.discarded, v)
		return nil
	}
	return []V{v}
}

func (ob *Outbox[K, V]) discard(values []V) {
	for _, v := range values {
		ob.o.Discard(v, nil)
	}
}

func (ob *Outbox[K, V]) wake() {
	select {
	case ob.kick <- struct{}{}:
	default:
	}
}

// loop replays queued writes on a kick or a flush interval while healthy,
// and on recovery or after a backoff while retrying.
func (ob *Outbox[K, V]) loop() {
	defer close(ob.done)
	backoff := ob.o.MinBackoff
	retrying := false
	var timer *time.Timer
	var up <-chan struct{}
	for {
		var tc <-chan time.Time
		if ob.Depth() > 0 {
			down := ob.avail.Down()
			if timer == nil {
				delay := backoff
				if !down && !retrying && ob.o.FlushInterval > 0 {
					delay = ob.o.FlushInterval
				}
				timer = time.NewTimer(delay)
			}
			tc = timer.C
			if down {
				up = ob.avail.Up()
			}
		} else {
			up = nil
		}
		select {
		case <-ob.stop:
			if timer != nil {
				timer.Stop()
			}
			return
		case <-ob.kick:
			// Hold onto this outage's recovery signal. If recovery arrives
			// before the next loop observes Down, the closed channel still
			// wakes the replay instead of leaving it on the retry timer.
			recovery := ob.avail.Up()
			select {
			case <-recovery:
			default:
				up = recovery
				continue
			}
			if backoff > ob.o.MinBackoff || ob.o.FlushInterval > 0 {
				continue
			}
		case <-tc:
			timer = nil
		case <-up:
		}
		up = nil
		if timer != nil {
			timer.Stop()
			timer = nil
		}
		// Nobody waits on a replay: its writers returned when they queued
		// it. It takes background turns, behind clients and index builds.
		ctx, cancel := context.WithCancel(MaintenanceWrite(perftrace.WithOrigin(context.Background(), "outbox: "+ob.o.Name)))
		go func() {
			select {
			case <-ob.abort:
				cancel()
			case <-ctx.Done():
			}
		}()
		result := ob.flush(ctx, false)
		cancel()
		retrying = result.outage
		if retrying {
			backoff = min(backoff*2, ob.o.MaxBackoff)
		} else {
			backoff = ob.o.MinBackoff
		}
	}
}

type outboxFlush struct {
	heldWritten, rejected, outstanding int
	outage                             bool
}

// flush replays ready writes oldest first until no more can be attempted.
func (ob *Outbox[K, V]) flush(ctx context.Context, closing bool) (result outboxFlush) {
	start := time.Now()
	defer func() {
		result.outstanding = ob.Depth()
		if result.heldWritten > 0 && !result.outage {
			ob.log.Info("store: database reachable; held writes written", "writes", result.heldWritten, "took", time.Since(start).Round(time.Millisecond))
		}
	}()
	for ctx.Err() == nil {
		ob.mu.Lock()
		if ob.closed && !closing {
			ob.mu.Unlock()
			return result
		}
		front := ob.order.Front()
		for front != nil && !ob.closed {
			e := front.Value.(*outboxEntry[K, V])
			direct := ob.direct[e.key]
			if ob.o.MergeByValue || direct == nil || len(e.waiting) == 0 && e.seq > direct.started {
				break
			}
			front = front.Next()
		}
		if front == nil {
			ob.mu.Unlock()
			return result
		}
		e := front.Value.(*outboxEntry[K, V])
		folded := ob.foldLocked(e)
		key, val, gen, seq := e.key, e.val, e.gen, e.seq
		held := e.held || ob.avail.Down()
		e.held = false // A merge during Apply may independently mark the newer value held.
		e.applying = true
		ob.mu.Unlock()
		ob.discard(folded)

		actx, cancel := context.WithTimeout(ctx, ob.o.Timeout)
		err := ob.apply(actx, key, val)
		timedOut := errors.Is(actx.Err(), context.DeadlineExceeded)
		cancel()
		ob.mu.Lock()
		e.applying = false
		discarded := e.discarded
		e.discarded = nil
		ob.mu.Unlock()
		ob.discard(discarded)
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			// Stopped mid-write (shutdown): keep the write for Close's
			// final attempt rather than dropping it as rejected.
			ob.mu.Lock()
			e.held = e.held || held
			ob.mu.Unlock()
			return result
		}
		if err != nil && (IsRetryableWrite(err) || timedOut && errors.Is(err, sql.ErrTxDone) || ob.o.Retry != nil && ob.o.Retry(err)) {
			if ob.avail != nil && !ob.avail.probeOnly && ctx.Err() == nil && !IsDatabaseWriteContention(err) {
				ob.avail.Fail(err)
			}
			ob.mu.Lock()
			e.held = true
			ob.lastErr = err.Error()
			ob.mu.Unlock()
			result.outage = true
			return result
		}
		ob.mu.Lock()
		if direct := ob.direct[key]; err == nil && direct != nil {
			direct.committed = max(direct.committed, seq)
		}
		removed := false
		if el, ok := ob.entries[key]; ok && el == front && e.gen == gen {
			removed = true
			if err != nil {
				ob.rejected++
				result.rejected++
			}
			ob.order.Remove(front)
			delete(ob.entries, key)
			ob.releaseSettledLocked(key)
			ob.releaseIdleLocked()
		} else if ok && el == front {
			// Merged with a newer value while writing: move it to the back
			// so one busy key cannot starve the rest.
			ob.order.MoveToBack(front)
		}
		ob.mu.Unlock()
		if err == nil {
			if held {
				result.heldWritten++
			}
			if ob.avail != nil && !ob.avail.probeOnly {
				ob.avail.OK()
			}
		} else if removed {
			ob.log.Warn("store: dropping a held write the database rejected", "err", err)
			if ob.o.Discard != nil {
				ob.o.Discard(val, err)
			}
		}
	}
	return result
}

// Pending returns a value that has yet to finish replay, including an
// active attempt. Use this only for queues that enqueue without direct writes.
// Call it before reading the rows the write lands in: a value leaves the
// queue only after its write commits, so a caller that reads the rows first
// can miss a write that finishes in between.
func (ob *Outbox[K, V]) Pending(key K) (V, bool) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if el := ob.entries[key]; el != nil {
		return el.Value.(*outboxEntry[K, V]).val, true
	}
	var zero V
	return zero, false
}

// Settled returns a channel that closes once key has left the queue: its
// write was written or dropped. It is nil when nothing is queued for key. As
// with Pending, call it before reading the rows the write lands in.
func (ob *Outbox[K, V]) Settled(key K) <-chan struct{} {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.entries[key] == nil {
		return nil
	}
	if ob.settled == nil {
		ob.settled = map[K][]chan struct{}{}
	}
	ch := make(chan struct{})
	ob.settled[key] = append(ob.settled[key], ch)
	return ch
}

func (ob *Outbox[K, V]) releaseSettledLocked(key K) {
	for _, ch := range ob.settled[key] {
		close(ch)
	}
	delete(ob.settled, key)
}

// PendingValues returns a snapshot in replay order, including the active write.
func (ob *Outbox[K, V]) PendingValues() []V {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	values := make([]V, 0, len(ob.entries))
	for entry := ob.order.Front(); entry != nil; entry = entry.Next() {
		values = append(values, entry.Value.(*outboxEntry[K, V]).val)
	}
	return values
}

// CountPending counts all entries and those matching a cheap predicate.
// It is intended for queues populated exclusively with Enqueue.
func (ob *Outbox[K, V]) CountPending(matches func(V) bool) (total, matching int) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	for _, el := range ob.entries {
		if matches(el.Value.(*outboxEntry[K, V]).val) {
			matching++
		}
	}
	return len(ob.entries), matching
}

// Idle returns a channel that closes once every queued write has been
// written or dropped, or nil when nothing is queued. A direct Write belongs
// to its caller and is not waited for.
func (ob *Outbox[K, V]) Idle() <-chan struct{} {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed || ob.order.Len() == 0 {
		return nil
	}
	ch := make(chan struct{})
	ob.idle = append(ob.idle, ch)
	return ch
}

func (ob *Outbox[K, V]) releaseIdleLocked() {
	if !ob.closed && ob.order.Len() > 0 {
		return
	}
	for _, ch := range ob.idle {
		close(ch)
	}
	ob.idle = nil
}

// Depth is the number of queued keys.
func (ob *Outbox[K, V]) Depth() int {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	return ob.order.Len()
}

// OutboxStatus is an outbox's state for health reports.
type OutboxStatus struct {
	Name     string `json:"name"`
	Depth    int    `json:"depth"`
	Dropped  int64  `json:"dropped,omitempty"`
	Rejected int64  `json:"rejected,omitempty"`
	// Oldest is when the oldest held write was queued.
	Oldest    time.Time `json:"oldest,omitzero"`
	LastError string    `json:"lastError,omitempty"`
}

// Status snapshots the outbox.
func (ob *Outbox[K, V]) Status() OutboxStatus {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	st := OutboxStatus{Name: ob.o.Name, Depth: ob.order.Len(), Dropped: ob.dropped, Rejected: ob.rejected}
	if st.Depth > 0 {
		st.LastError = ob.lastErr
		for el := ob.order.Front(); el != nil; el = el.Next() {
			if q := el.Value.(*outboxEntry[K, V]).queued; st.Oldest.IsZero() || q.Before(st.Oldest) {
				st.Oldest = q
			}
		}
	}
	return st
}

// Close stops the replay goroutine, then makes one last attempt (bounded
// by ctx) to write what is still held. It returns an error naming how many
// writes were lost.
func (ob *Outbox[K, V]) Close(ctx context.Context) error {
	ob.mu.Lock()
	if ob.closed {
		ob.mu.Unlock()
		return ob.waitClosed(ctx)
	}
	ob.closed = true
	before := ob.rejected
	ob.releaseIdleLocked()
	ob.mu.Unlock()
	close(ob.stop)
	select {
	case <-ob.done:
	case <-ctx.Done():
		close(ob.abort)
		<-ob.done
	}

	ob.mu.Lock()
	// Include any rejection by the replay loop as shutdown began.
	rejected := ob.rejected - before
	ob.mu.Unlock()
	result := ob.flush(ctx, true)
	rejected += int64(result.rejected)
	for backoff := ob.o.MinBackoff; result.outage && ctx.Err() == nil; backoff = min(2*backoff, ob.o.MaxBackoff) {
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
			result = ob.flush(ctx, true)
			rejected += int64(result.rejected)
		}
	}
	if rejected > 0 || result.outstanding > 0 {
		ob.closeErr = fmt.Errorf("store: %s: %d held writes rejected, %d still outstanding at shutdown: %w",
			ob.o.Name, rejected, result.outstanding, errOutboxLost)
	}
	close(ob.closeDone)
	return ob.closeErr
}

func (ob *Outbox[K, V]) waitClosed(ctx context.Context) error {
	select {
	case <-ob.closeDone:
		return ob.closeErr
	case <-ctx.Done():
		// Prefer the terminal outcome if both channels are ready.
		select {
		case <-ob.closeDone:
			return ob.closeErr
		default:
			return ctx.Err()
		}
	}
}

var errOutboxLost = errors.New("held writes were not saved")
