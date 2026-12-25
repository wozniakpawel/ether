package state

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/store"
)

// pendingWrites serializes and coalesces watch changes by viewer and item.
// It is used for standalone SQLite, where another writer can hold the gate
// long enough to outlive a player's final request.
const pendingCapacity = 4096

type pendingWrite struct {
	progress progressWrite
	received time.Time
	kind     watchActionKind
	seq      uint64
}
type pendingFence struct {
	done      chan struct{}
	remaining int
	err       error
}

type pendingWrites struct {
	fences  map[int64]*pendingFence
	retired map[int64]struct{}
	mu      sync.Mutex
	entries map[progressKey]pendingWrite
	work    lifecycle.Activity
	seq     uint64
	closed  bool
	wake    chan struct{}
	stop    chan struct{}
	done    chan struct{}
	s       *State
}

func newPendingWrites(s *State) *pendingWrites {
	// Pending revisions may be embedded in durable row views. Start each
	// queue with a fresh sequence range so a crash cannot revive an old one.
	p := &pendingWrites{s: s, seq: uint64(time.Now().UnixNano()), entries: make(map[progressKey]pendingWrite), wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	go p.run()
	return p
}
func (p *pendingWrites) put(k progressKey, w pendingWrite) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, retired := p.retired[k.user]; retired {
		return false, core.ErrUnauthorized
	}
	if p.fences[k.user] != nil {
		return false, core.ErrNotAvailable
	}
	if p.closed {
		return false, errors.New("state: pending writes closed")
	}
	old, ok := p.entries[k]
	if !ok && len(p.entries) >= pendingCapacity {
		p.s.log.Warn("state: pending watch writes full", "capacity", pendingCapacity)
		return false, errors.New("state: pending watch writes full")
	}
	if w.progress.at.IsZero() {
		w.progress.at = p.s.now().UTC()
	}
	w.progress.kind = w.kind
	w.received = w.progress.at
	if ok {
		if w.received.Before(old.received) {
			return false, nil
		}
		var keep bool
		w.progress, keep = mergePendingWatch(old.progress, w.progress, p.s.ResumeAfter())
		if !keep {
			return false, nil
		}
	}
	p.seq++
	w.seq = p.seq
	if w.progress.manual() {
		w.progress.membershipSeq = p.seq
	}
	if !ok {
		p.work.Add()
	}
	p.entries[k] = w
	p.s.gen.Add(1)
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return true, nil
}

// FenceViewerWrites closes admission for both viewers and waits for the queue
// worker to persist their accepted writes. An aborted change reopens admission.
func (s *State) FenceViewerWrites(ctx context.Context, from, into int64) (func(bool), error) {
	if s.pending == nil {
		return func(bool) {}, nil
	}
	p := s.pending
	p.mu.Lock()
	if p.fences[from] != nil || into != 0 && p.fences[into] != nil {
		p.mu.Unlock()
		return nil, core.ErrNotAvailable
	}
	if p.fences == nil {
		p.fences = make(map[int64]*pendingFence)
	}
	fence := &pendingFence{done: make(chan struct{})}
	p.fences[from] = fence
	if into != 0 {
		p.fences[into] = fence
	}
	for k := range p.entries {
		if p.fences[k.user] == fence {
			fence.remaining++
		}
	}
	if fence.remaining == 0 {
		close(fence.done)
	}
	p.mu.Unlock()
	release := func(committed bool) {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.fences, from)
		delete(p.fences, into)
		if committed {
			if p.retired == nil {
				p.retired = make(map[int64]struct{})
			}
			p.retired[from] = struct{}{}
		}
	}
	select {
	case <-fence.done:
		if fence.err == nil {
			return release, nil
		}
		release(false)
		return nil, fence.err
	case <-ctx.Done():
		release(false)
		return nil, ctx.Err()
	case <-p.stop:
		release(false)
		return nil, core.ErrNotAvailable
	}
}

func (p *pendingWrites) acknowledgeFenceLocked(user int64) {
	if fence := p.fences[user]; fence != nil {
		fence.remaining--
		if fence.remaining == 0 && fence.err == nil {
			close(fence.done)
		}
	}
}

func (p *pendingWrites) snapshot(user int64, keys []core.RatingKey) map[core.RatingKey]pendingWrite {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[core.RatingKey]pendingWrite)
	for _, key := range keys {
		if w, ok := p.entries[progressKey{user, key}]; ok {
			out[key] = w
		}
	}
	return out
}

// room reports whether n more writes fit.
func (p *pendingWrites) room(n int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closed && len(p.entries)+n <= pendingCapacity
}

func (p *pendingWrites) userKeys(user int64) []core.RatingKey {
	p.mu.Lock()
	defer p.mu.Unlock()
	var keys []core.RatingKey
	for k := range p.entries {
		if k.user == user {
			keys = append(keys, k.key)
		}
	}
	return keys
}
func (p *pendingWrites) next() (progressKey, pendingWrite, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var key progressKey
	var w pendingWrite
	found := false
	for k, v := range p.entries {
		if !found || v.seq < w.seq {
			key, w, found = k, v, true
		}
	}
	return key, w, found
}
func (p *pendingWrites) apply(ctx context.Context, k progressKey, w pendingWrite) error {
	err := p.s.applyWatchChain(ctx, k, w.progress, true)
	// database/sql can roll back on its own when the attempt expires. If
	// that rollback wins the race with Commit, Commit returns ErrTxDone.
	if errors.Is(err, sql.ErrTxDone) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ctx.Err()
	}
	return err
}
func (p *pendingWrites) remove(k progressKey, seq uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w, ok := p.entries[k]; ok && w.seq == seq {
		delete(p.entries, k)
		p.work.Done()
		p.acknowledgeFenceLocked(k.user)
	}
}

// A producer can extend the chain while its former head is flushing.
// Keep only the newer actions in the queue, leaving read snapshots intact.
func (p *pendingWrites) acknowledge(k progressKey, applied pendingWrite) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w, ok := p.entries[k]
	if !ok {
		return
	}
	if w.seq == applied.seq {
		delete(p.entries, k)
		p.work.Done()
		p.acknowledgeFenceLocked(k.user)
		return
	}
	actions := watchActions(w.progress.before, applied.progress.at)
	var before *progressWrite
	for i := len(actions) - 1; i >= 0; i-- {
		action := *actions[i]
		action.before = before
		before = &action
	}
	w.progress.before = before
	p.entries[k] = w
}

func (p *pendingWrites) run() {
	defer close(p.done)
	for {
		k, w, ok := p.next()
		if !ok {
			select {
			case <-p.stop:
				return
			case <-p.wake:
				continue
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		err := p.apply(ctx, k, w)
		cancel()
		if err == nil {
			p.acknowledge(k, w)
			continue
		}
		if !store.IsWriteContention(err) {
			p.mu.Lock()
			current, queued := p.entries[k]
			if !queued {
				// A synchronous write already folded this queued action.
				p.mu.Unlock()
				continue
			}
			fence := p.fences[k.user]
			if fence != nil {
				if fence.err == nil {
					fence.err = err
					close(fence.done)
				}
			} else if current.seq == w.seq {
				delete(p.entries, k)
				p.work.Done()
			}
			p.mu.Unlock()
			if fence == nil {
				p.s.log.Warn("state: dropping watch write that cannot be applied", "user", k.user, "key", k.key, "kind", w.kind, "err", err)
				continue
			}
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-p.stop:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
func (p *pendingWrites) close(ctx context.Context) error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.stop)
	}
	p.mu.Unlock()
	// App shutdown can seal and drain before State.Close runs. If the
	// worker already stopped, an expired deadline still permits an empty
	// queue to close successfully.
	select {
	case <-p.done:
	default:
		select {
		case <-p.done:
		case <-ctx.Done():
			p.s.log.Warn("state: pending watch writes could not be flushed", "err", ctx.Err())
			return ctx.Err()
		}
	}
	for {
		k, w, ok := p.next()
		if !ok {
			return nil
		}
		if err := p.apply(ctx, k, w); err != nil {
			if store.IsWriteContention(err) {
				p.s.log.Warn("state: pending watch writes could not be flushed", "err", err)
				return err
			}
			p.s.log.Warn("state: dropping watch write that cannot be applied", "user", k.user, "key", k.key, "kind", w.kind, "err", err)
		}
		p.remove(k, w.seq)
	}
}
func sortPendingStatuses(statuses []core.WatchStatus) {
	sort.SliceStable(statuses, func(i, j int) bool {
		if statuses[i].LastViewedAt.Equal(statuses[j].LastViewedAt) {
			return statuses[i].UpdatedAt.After(statuses[j].UpdatedAt)
		}
		return statuses[i].LastViewedAt.After(statuses[j].LastViewedAt)
	})
}
