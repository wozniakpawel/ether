package debrid

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type directRangeKey struct{}

type directTailKey struct{}

const directPlaybackHeadroom = 1.5

// A direct HTTP response owns one group of runs at a time. Keep their
// flights until consumed so a fast later run cannot evict its own bytes
// before the ordered response reaches them, even with disk caching off.
// Near the end of a group that has arrived, the next one may be on its way
// already (see early); groupEnd is then the end of that one.
type directRange struct {
	end, groupEnd int64
	lanes         int64 // connections the group was asked for with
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
	perConnection = f.speedNowLocked()
	f.bmu.Unlock()
	return min(configured, cap(f.conns), hostCap), perConnection, f.bitrateFloor.Load()
}

// DirectPlaybackCapacity reports the measured ceiling in bytes per second
// for selecting a release on a later play.
func (s *httpSource) DirectPlaybackCapacity() float64 {
	if p, _ := s.f.payload(); p.PluginStream {
		return 0
	}
	limit, _, _ := s.f.directCapacity()
	s.f.bmu.Lock()
	defer s.f.bmu.Unlock()
	return float64(limit) * s.f.tput
}

// A running request shows within seconds that its connection has become slow.
// The average moves only when a whole request ends, which then takes long.
const (
	liveSpeedSample = 2 * time.Second
	liveSpeedFor    = 5 * time.Second
)

// liveSample measures one running request.
type liveSample struct {
	at  time.Time
	got int64
}

func (l *liveSample) note(f *remoteFile, got int64) {
	now := f.e.now()
	took := now.Sub(l.at)
	if took < liveSpeedSample || got <= l.got {
		return
	}
	speed := float64(got-l.got) / took.Seconds()
	l.at, l.got = now, got
	f.bmu.Lock()
	f.liveSpeed, f.liveAt = speed, now
	f.bmu.Unlock()
}

// speedNowLocked is the speed of one connection: its average, or less while a
// running request shows less.
func (f *remoteFile) speedNowLocked() float64 {
	if f.liveSpeed > 0 && f.liveSpeed < f.tput && f.e.now().Sub(f.liveAt) < liveSpeedFor {
		return f.liveSpeed
	}
	return f.tput
}

// smallestHoleLane keeps a lost piece from being cut into many requests.
const smallestHoleLane = 2 << 20

// lost counts the blocks from first on that this group asked for and will not
// get, because their request gave its connection to a more urgent one or the
// server refused it and that pause is over. The player needs them now, so they
// are asked for like a new group, not piece by piece on one connection.
func (r *directRange) lost(f *remoteFile, first int64) (n int64) {
	if first >= r.groupEnd || f.isRateLimited() {
		return 0
	}
	f.bmu.Lock()
	defer f.bmu.Unlock()
	for idx := first; idx < r.groupEnd; idx++ {
		fl := r.flights[idx]
		if fl == nil || f.inMemoryLocked(idx) {
			break
		}
		select {
		case <-fl.done:
		default:
			return n
		}
		if until, refused := mediaRefusedUntil(fl.err); !errors.Is(fl.err, errRunCancelled) && (!refused || f.e.now().Before(until)) {
			break // served, or the reader has to see why not
		}
		n++
	}
	return n
}

// directLanes is how many connections a direct play asks with, out of limit, and
// whether one is clearly faster than the film.
func (f *remoteFile) directLanes() (lanes int64, limit int, fast bool) {
	limit, rate, bitrate := f.directCapacity()
	// A live response gets a share of the budget at each refill. The
	// admission gate still prioritizes a new viewer's head if earlier
	// responses started before it arrived and are using the spare slots.
	// Rounded up: no connection may stay unused while a film needs it.
	viewers := max(1, int(f.e.directRanges.Load()))
	lanes = int64(max(1, (limit+viewers-1)/viewers))
	if rate > 0 && bitrate > 0 {
		lanes = int64(math.Ceil(min(float64(lanes), directPlaybackHeadroom*float64(bitrate)/rate)))
		fast = rate >= directPlaybackHeadroom*float64(bitrate)
	}
	return lanes, limit, fast
}

// spread gives the rest of a running request to further connections when the one
// it has became too slow for the film. Else nobody looks before the whole group
// is through, and meanwhile the picture stands. If the server refuses the new
// requests at that very moment, only the shorter rest of the running one is left.
func (r *directRange) spread(f *remoteFile, ctx context.Context, first, maxRun int64) {
	lanes, _, _ := f.directLanes()
	if lanes <= r.lanes || f.isRateLimited() {
		return
	}
	f.bmu.Lock()
	var run *reserveRun // the one with the most still to come
	var from, left int64
	for idx := first; idx < r.groupEnd; idx++ {
		fl := r.flights[idx]
		if fl == nil || fl.run == nil || fl.run == run {
			continue
		}
		next := fl.run.next.Load() + 1 // it moves on while this looks
		if n := min(fl.run.cut, fl.run.first+int64(len(fl.run.fls))) - next; n > left {
			run, from, left = fl.run, next, n
		}
	}
	parts := min(lanes-r.lanes+1, (left*f.e.block)/smallestHoleLane)
	if parts < 2 {
		f.bmu.Unlock()
		return
	}
	stride := (left + parts - 1) / parts
	lo, end := from+stride, from+left
	f.endReserveLocked(run, lo, errRunCancelled, true)
	r.lanes += parts - 1
	f.bmu.Unlock()
	ctx = context.WithValue(ctx, directTailKey{}, true)
	for ; lo < end; lo += stride {
		n := min(stride, end-lo)
		runCtx := ctx
		if n > maxRun {
			runCtx = context.WithValue(runCtx, spanFallbackKey{}, maxRun)
		}
		f.startRunRecording(runCtx, lo, n, fetchUrgent, false, r.flights)
	}
}

// follow asks for what comes after the group once fewer of its requests are
// running than the film needs. The requests of a group end at different times:
// the reserve cuts one, or one waits for a connection that another film has. The
// last would then run alone, on a line that just carries the film, while a
// connection is free. What a reserve holds stays with it, and a connection that
// is clearly faster than the film needs none of this.
func (r *directRange) follow(f *remoteFile, ctx context.Context, first, maxRun int64) {
	if f.isRateLimited() || !f.slowConnections() {
		return
	}
	lanes, _, _ := f.directLanes()
	window := max(1, int64(maxReadAheadBytes)/f.e.block)
	size := min(f.e.spanLimit(maxRun), (window+lanes-1)/lanes, r.end-r.groupEnd)
	if lanes < 2 || size <= 0 || r.groupEnd-first+size > window {
		return
	}
	f.bmu.Lock()
	running, failed := make(map[*atomic.Bool]bool), false // by request
	for idx, fl := range r.flights {
		if idx < first {
			delete(r.flights, idx) // the player has it
			continue
		}
		select {
		case <-fl.done:
			failed = failed || fl.err != nil
		default:
			running[fl.demand] = true
		}
	}
	lo, hi := r.groupEnd, r.groupEnd
	for hi < lo+size && f.flights[hi] == nil {
		hi++
	}
	f.bmu.Unlock()
	// After a refusal or a broken connection the reader decides what is next.
	if failed || int64(len(running)) >= lanes || hi == lo {
		return
	}
	for lo < hi && f.diskHas(ctx, lo) {
		lo++
	}
	r.groupEnd = hi
	if lo == hi {
		return
	}
	ctx = context.WithValue(ctx, directTailKey{}, true)
	if hi-lo > maxRun {
		ctx = context.WithValue(ctx, spanFallbackKey{}, maxRun)
	}
	f.startRunRecording(ctx, lo, hi-lo, fetchUrgent, false, r.flights)
}

// early reports that the group after this one is to be asked for now, while
// the reader still has at most lowWater bytes of this one before him. On a
// connection clearly faster than the film a group is one request that arrives in
// a moment, and the connection then rests until the reader is through it. Asked
// only at the end, the next request leaves him waiting for its first byte at
// every group. It is the same request, sent sooner: no more of them, and none
// while one is running, has failed or the server refuses. A connection that just
// carries the film is kept busy by follow, and whoever already brings the next
// block is left to it.
func (r *directRange) early(f *remoteFile, first, lowWater int64) bool {
	lowWater = min(lowWater, maxReadAheadBytes/2)
	if r.groupEnd >= r.end || (r.groupEnd-first)*f.e.block > lowWater || f.isRateLimited() {
		return false
	}
	if _, _, fast := f.directLanes(); !fast {
		return false
	}
	f.bmu.Lock()
	defer f.bmu.Unlock()
	if f.flights[r.groupEnd] != nil {
		return false
	}
	for idx := first; idx < r.groupEnd; idx++ {
		fl := r.flights[idx]
		if fl == nil {
			continue
		}
		select {
		case <-fl.done:
			if fl.err != nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// fill asks for the group that starts at first when the reader has left the
// last one, and for the one after it when early says so: at most one group
// beyond the one being read. lowWater zero never asks early.
func (r *directRange) fill(f *remoteFile, ctx context.Context, first, maxRun, lowWater int64) {
	if first >= r.end {
		return
	}
	reader := first
	hole := r.lost(f, first)
	if first < r.groupEnd && hole == 0 {
		r.spread(f, ctx, first, maxRun)
		r.follow(f, ctx, first, maxRun)
		if !r.early(f, first, lowWater) {
			return
		}
		first = r.groupEnd
	}
	lanes, limit, fast := f.directLanes()
	if lanes == 1 && limit > 1 && !fast {
		// With several viewers a response has one connection, and its reserve
		// has the other. Both must bring what comes next, not the same bytes.
		f.bmu.Lock()
		if fl := f.flights[first]; fl != nil && fl.reserve != nil {
			lanes = 2
		}
		f.bmu.Unlock()
	}
	asking := new(laneGroup)
	f.bmu.Lock()
	jumped := f.reservedLocked(first)
	f.bmu.Unlock()
	if jumped {
		// The player is ahead of his reserve. It keeps its connection until
		// the server has accepted these requests, or it would be gone as well
		// if they are refused. The last lane follows on that connection.
		asking = newJumpGroup()
	}
	windowRun := f.e.spanLimit(maxRun)
	window := max(1, int64(maxReadAheadBytes)/f.e.block)
	group := min(r.end-first, window, lanes*min(windowRun, window))
	if hole > 0 {
		group = min(group, hole)
		lanes = min(lanes, max(1, (group*f.e.block+smallestHoleLane-1)/smallestHoleLane))
	} else {
		r.groupEnd, r.lanes = first+group, lanes
		if first == reader {
			r.flights = make(map[int64]*blockFlight)
		}
	}
	stride := (group + lanes - 1) / lanes
	end := first + group
	// The lanes that a reserve holds and has not reached ask for their blocks
	// themselves. All of them are known before the first can be answered. A
	// single lane has nothing to gain from it, unless the reserve is behind.
	taking := make(map[int64]*directLane)
	if lanes > 1 || jumped {
		f.bmu.Lock()
		for lo := first; lo < end; lo += stride {
			if f.laneTakesLocked(lo, min(lo+stride, end)) {
				if jumped && len(asking.lanes) > 0 && len(asking.lanes) >= limit-1 {
					taking[lo] = f.newLaneLocked(new(laneGroup), lo)
					taking[lo].follows = asking
					continue
				}
				taking[lo] = f.newLaneLocked(asking, lo)
			}
		}
		f.bmu.Unlock()
	}
	for lo := first; lo < end; lo += stride {
		hi := min(lo+stride, end)
		lane := taking[lo]
		runCtx := ctx
		if lo != reader {
			runCtx = context.WithValue(runCtx, directTailKey{}, true)
		}
		if lane != nil {
			runCtx = context.WithValue(runCtx, directLaneKey{}, lane)
		}
		started := false
		for idx := lo; idx < hi; idx++ {
			f.bmu.Lock()
			fl := f.flights[idx]
			if fl != nil && fl.lane != nil {
				fl = fl.lane // another response has asked for it
			}
			needed := !f.inMemoryLocked(idx) || lane != nil && f.reservedLocked(idx)
			f.bmu.Unlock()
			needed = needed && !f.onDisk(idx)
			if fl != nil {
				r.flights[idx] = fl
			}
			if needed {
				if hi-idx > maxRun {
					runCtx = context.WithValue(runCtx, spanFallbackKey{}, maxRun)
				}
				_, started = f.startRunRecording(runCtx, idx, hi-idx, fetchUrgent, false, r.flights)
				break
			}
		}
		if lane != nil && !started {
			f.bmu.Lock()
			lane.answeredLocked(f, true) // nothing left to ask for
			f.bmu.Unlock()
		}
	}
}

// reserveRequest is how many blocks the reserve asks for at once. What one
// request has claimed nobody else asks for, so it must not be large on a
// connection that is not clearly faster than the film. An encoder would come up
// behind the reserve there and wait for that single connection to the end.
// Nor may it be large when nobody knows how fast the film is.
func (f *remoteFile) reserveRequest() int64 {
	maxRun, _, _ := f.e.tuning()
	if f.bitrateFloor.Load() <= 0 || f.slowConnections() {
		return maxRun
	}
	return f.backgroundRun(maxRun)
}

// reservePast asks for what comes after the player's own requests when they hold
// block idx, for which the reserve would wait. They end at different times, and
// the player asks for no more before the end of his range. Until then the last of
// them runs alone while connections are free that the film needs.
func (f *remoteFile) reservePast(ctx context.Context, idx, end int64) {
	// Where only one connection is allowed none is free, and yet this stays: the
	// reserve then holds the player's next bytes, and he takes them over with his own
	// request. Without it read-ahead holds the first 8 MB of his next range, and his
	// request for the rest can get the only connection before that: the player waited
	// 15 seconds for one read, in a third of the test's runs.
	// With several viewers a free connection belongs to the one who has less.
	if f.isRateLimited() || !f.slowConnections() || f.e.directRanges.Load() > 1 {
		return
	}
	f.bmu.Lock()
	next := idx
	for next < end && f.flights[next] != nil && f.flights[next].run != nil {
		next++
	}
	open := next > idx && next < end && f.flights[next] == nil && !f.inMemoryLocked(next)
	f.bmu.Unlock()
	if open && !f.onDisk(next) {
		f.startRun(ctx, next, min(f.reserveRequest(), end-next), fetchPrefetch, false)
	}
}

// slowConnections reports connections measured to be not clearly faster than
// the film, so that it takes several of them.
func (f *remoteFile) slowConnections() bool {
	_, speed, film := f.directCapacity()
	return speed > 0 && speed < directPlaybackHeadroom*float64(film)
}

// PrefetchPlaybackRange warms only the open representation at the playhead.
// It shares the file's background admission. It skips what lies before the
// client's newest Range. Everything from start to next is stored, the last
// unbroken stretch of it. Without any, both are offset.
func (s *httpSource) PrefetchPlaybackRange(ctx context.Context, window *core.WarmReadWindow, offset, length int64) (start, next int64, err error) {
	f := s.f
	if f.e.passThrough() || offset < 0 || length <= 0 || offset >= f.size {
		return offset, offset, core.ErrNotAvailable
	}
	end := offset + min(length, f.size-offset)
	ctx = withKeepOnly(core.WithWarmReadWindow(core.WithReadOrigin(ctx, "playback.reserve", "resume"), window))
	// A Range often starts well ahead of the last reported viewer position.
	// Obsolete runs may be retired while we wait for them.
	start, next = offset, offset
	for at := offset; at < end; {
		if err := ctx.Err(); err != nil {
			return start, next, err
		}
		if newest := window.Offset(); newest >= end {
			break
		} else if newest/f.e.block > at/f.e.block {
			at = newest
		}
		idx := at / f.e.block
		if !f.diskHas(ctx, idx) {
			f.reservePast(ctx, idx, (end-1)/f.e.block+1)
			blocks := min(f.reserveRequest(), (end-1)/f.e.block-idx+1)
			data, err := f.prefetchBlock(ctx, idx, blocks)
			if errors.Is(err, errRunCancelled) && ctx.Err() == nil {
				if window.Offset()/f.e.block > idx {
					continue
				}
				// A seek or foreground request took this flight. Join the
				// replacement at the same block before abandoning the fill.
				data, err = f.prefetchBlock(ctx, idx, blocks)
			}
			if err != nil {
				return start, next, err
			}
			f.keep(ctx, idx, data)
			if !f.diskHas(ctx, idx) {
				f.diskPut(ctx, idx, data)
				if !f.diskHas(ctx, idx) {
					return start, next, core.ErrNotAvailable
				}
			}
		}
		if at > next { // skipped
			start = at
		}
		at = min(end, (idx+1)*f.e.block)
		next = at
	}
	return start, next, ctx.Err()
}
