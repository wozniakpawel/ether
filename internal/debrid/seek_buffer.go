package debrid

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

const (
	historyBytesPerFile = 32 << 20
	historyBytesTotal   = 128 << 20
)

type passThroughCache interface{ PassThrough() bool }

func (e *Engine) passThrough() bool {
	if cache, ok := e.cache.(passThroughCache); ok {
		return cache.PassThrough()
	}
	return e.cache == nil
}

type historyKey struct {
	file  *remoteFile
	block int64
}

// rememberDelivery retains immutable blocks that made it into a foreground
// read. The engine LRU owns the bytes; the per-file LRU only tracks keys.
func (s *httpSource) rememberDelivery(idx int64, data []byte) {
	f, e := s.f, s.f.e
	if e.history == nil || f.pinnedBlock(idx) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	e.historyMu.Lock()
	defer e.historyMu.Unlock()
	if f.delivered == nil {
		f.delivered = lru.New(lru.Options[int64, struct{}]{
			MaxEntries: int(max(1, historyBytesPerFile/e.block)),
			OnEvict: func(idx int64, _ struct{}) {
				e.history.Remove(historyKey{f, idx})
			},
		})
	}
	f.delivered.Add(idx, struct{}{})
	e.history.Add(historyKey{f, idx}, data)
}

func (f *remoteFile) historyBlock(idx int64) []byte {
	e := f.e
	if e.history == nil {
		return nil
	}
	e.historyMu.Lock()
	defer e.historyMu.Unlock()
	data, _ := e.history.Peek(historyKey{f, idx})
	return data
}

func (f *remoteFile) clearHistory() {
	e := f.e
	if e.history == nil {
		return
	}
	e.historyMu.Lock()
	defer e.historyMu.Unlock()
	if f.delivered != nil {
		for idx := range f.delivered.All() {
			e.history.Remove(historyKey{f, idx})
		}
		f.delivered = nil
	}
}

// warmSeekNeighbours starts at most two short speculative runs alongside
// demand. They share the seek epoch and the existing read-ahead slots, so
// they can be joined by the next range or retired by a newer cold seek.
func (f *remoteFile) warmSeekNeighbours(ctx context.Context, first, demandBlocks int64, backward bool, span core.DirectSeekSpan) bool {
	maxRun, conns, fixed := f.e.tuning()
	run := min(maxRun, freshRunBlocks, (memBlocksPerFile-demandBlocks)/2)
	if run < 1 || conns < 2 || fixed < 0 || f.isRateLimited() {
		return false
	}
	ahead := first + demandBlocks
	var behind, warmEnd int64
	if lo, hi := span(first * f.e.block); hi > lo {
		behind = max(0, first-lo/f.e.block)
		warmEnd = (hi + f.e.block - 1) / f.e.block
	}
	if backward {
		behind = max(behind, 2*run)
	}
	ctx = core.WithReadOrigin(ctx, "debrid.seek", "direct-play neighbours")
	startedAny := false
	for range 2 {
		start, count := ahead, run
		if behind > 0 {
			count = min(run, behind, first)
			behind -= count
			first -= count
			start = first
		} else {
			if warmEnd > ahead {
				count = min(count, warmEnd-ahead)
			}
			ahead += count
		}
		if count <= 0 || start < 0 || start >= f.nblocks || ctx.Err() != nil {
			break
		}
		for count > 0 && f.present(start) {
			start++
			count--
		}
		if count == 0 {
			continue
		}
		select {
		case f.raSlots <- struct{}{}:
		default:
			return startedAny
		}
		if _, started := f.startRun(ctx, start, count, fetchReadAhead, true); started {
			startedAny = true
		} else {
			<-f.raSlots
		}
	}
	return startedAny
}
