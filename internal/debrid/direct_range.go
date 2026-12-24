package debrid

import (
	"context"
	"errors"
	"math"

	"github.com/braedonsaunders/ether/internal/core"
)

type directRangeKey struct{}

type directTailKey struct{}

const directPlaybackHeadroom = 1.5

// A direct HTTP response owns one group of runs at a time. Keep their
// flights until consumed so a fast later run cannot evict its own bytes
// before the ordered response reaches them, even with disk caching off.
// The group slides forward before it runs out: once all of it has arrived
// and the reader is near its end, the next runs extend it to at most one full
// group past the reader.
type directRange struct {
	end, groupEnd int64
	flights       map[int64]*blockFlight
}

func (s *httpSource) WithDirectRange(ctx context.Context, offset, length int64) (context.Context, func()) {
	f := s.f
	if length <= 2<<20 || offset < 0 || offset >= f.size || f.isRateLimited() {
		return ctx, func() {}
	}
	if p, _ := f.payload(); p.PluginStream {
		return ctx, func() {}
	}
	end := offset + min(length, f.size-offset)
	f.e.directRanges.Add(1)
	return context.WithValue(ctx, directRangeKey{}, &directRange{
		end: (end-1)/f.e.block + 1,
	}), func() { f.e.directRanges.Add(-1) }
}

// directCapacity uses the existing per-connection sample and the full
// provider budget. Queueing behind another viewer is excluded from the sample.
func (f *remoteFile) directCapacity() (limit int, perConnection float64, bitrate int64) {
	_, configured, _ := f.e.tuning()
	p, _ := f.payload()
	hostCap, _ := f.e.limit.current(dialAddr(p.URL))
	f.bmu.Lock()
	perConnection = f.tput
	f.bmu.Unlock()
	return min(configured, cap(f.conns), hostCap), perConnection, f.bitrateFloor.Load()
}

// DirectPlaybackCapacity reports the measured ceiling in bytes per second
// for selecting a release on a later play.
func (s *httpSource) DirectPlaybackCapacity() float64 {
	if p, _ := s.f.payload(); p.PluginStream {
		return 0
	}
	limit, perConnection, _ := s.f.directCapacity()
	return float64(limit) * perConnection
}

// arriving reports whether a run of the current group is still in flight.
func (r *directRange) arriving() bool {
	for _, fl := range r.flights {
		select {
		case <-fl.done:
		default:
			return true
		}
	}
	return false
}

// fill starts the runs of the group at first. Within a group it does nothing
// until at most lowWater bytes of it are left; zero waits for the group's end.
func (r *directRange) fill(f *remoteFile, ctx context.Context, first, maxRun, lowWater int64) {
	if first >= r.end {
		return
	}
	left := max(0, r.groupEnd-first)
	if left > 0 && (left*f.e.block > lowWater || r.groupEnd >= r.end || r.arriving() || f.isRateLimited()) {
		return
	}
	limit, rate, bitrate := f.directCapacity()
	// A live response gets a share of the budget at each refill. The
	// admission gate still prioritizes a new viewer's head if earlier
	// responses started before it arrived and are using the spare slots.
	viewers := max(1, int(f.e.directRanges.Load()))
	lanes := int64(max(1, limit/viewers))
	if rate > 0 && bitrate > 0 {
		lanes = int64(math.Ceil(min(float64(lanes), directPlaybackHeadroom*float64(bitrate)/rate)))
	}
	windowRun := f.e.spanLimit(maxRun)
	window := max(1, int64(maxReadAheadBytes)/f.e.block)
	group := min(window, lanes*min(windowRun, window))
	if left > group/2 {
		return // extend by half a group or more, not by a block per read
	}
	group = min(r.end-first, group)
	stride := (group + lanes - 1) / lanes
	if left == 0 {
		r.flights = make(map[int64]*blockFlight)
	}
	r.groupEnd = first + group
	for lo := first + left; lo < r.groupEnd; lo += stride {
		hi := min(lo+stride, r.groupEnd)
		runCtx := ctx
		if lo != first {
			runCtx = context.WithValue(runCtx, directTailKey{}, true)
		}
		for idx := lo; idx < hi; idx++ {
			f.bmu.Lock()
			fl := f.flights[idx]
			present := f.presentLocked(idx)
			f.bmu.Unlock()
			if fl != nil {
				r.flights[idx] = fl
			}
			if !present {
				if hi-idx > maxRun {
					runCtx = context.WithValue(runCtx, spanFallbackKey{}, maxRun)
				}
				f.startRunRecording(runCtx, idx, hi-idx, fetchUrgent, false, r.flights)
				break
			}
		}
	}
}

// PrefetchPlaybackRange warms only the open representation at the playhead.
// It shares the file's background admission and never acquires a new link.
func (s *httpSource) PrefetchPlaybackRange(ctx context.Context, window *core.WarmReadWindow, offset, length int64) (int64, error) {
	f := s.f
	if f.e.passThrough() || offset < 0 || length <= 0 || offset >= f.size {
		return offset, core.ErrNotAvailable
	}
	end := offset + min(length, f.size-offset)
	maxRun, _, _ := f.e.tuning()
	maxRun = f.backgroundRun(maxRun)
	ctx = core.WithWarmReadWindow(core.WithReadOrigin(ctx, "playback.reserve", "resume"), window)
	// A Range often starts well ahead of the last reported viewer position.
	// Obsolete runs may be retired while we wait for them.
	for next := offset; next < end; {
		if err := ctx.Err(); err != nil {
			return next, err
		}
		next = min(end, max(next, window.Offset()))
		if next == end {
			break
		}
		idx := next / f.e.block
		if !f.diskHas(ctx, idx) {
			blocks := (end-1)/f.e.block - idx + 1
			data, err := f.prefetchBlock(ctx, idx, min(maxRun, blocks))
			if errors.Is(err, errRunCancelled) && ctx.Err() == nil {
				if window.Offset()/f.e.block > idx {
					continue
				}
				// A seek or foreground request took this flight. Join the
				// replacement at the same block before abandoning the fill.
				data, err = f.prefetchBlock(ctx, idx, min(maxRun, blocks))
			}
			if err != nil {
				return next, err
			}
			if !f.diskHas(ctx, idx) {
				f.diskPut(idx, data)
				if !f.diskHas(ctx, idx) {
					return next, core.ErrNotAvailable
				}
			}
		}
		next = min(end, (idx+1)*f.e.block)
	}
	return end, ctx.Err()
}
