package debrid

import (
	"context"
	"math"
	"sync/atomic"
	"time"
)

// A playback reserve asks for far more than it has read, in one request. A
// direct play beside it needs the same blocks sooner, on connections of its own.
// Its lanes ask for them while the reserve keeps them. Once the server has
// answered, the reserve ends before the first of them. If it refuses, the
// reserve brings the blocks as if nobody had asked.

// reserveRun is one request of a playback reserve. Its producer settles the
// blocks before cut. Whoever lowers cut settles those from there on, so that
// each block is settled exactly once, also one that has left the flight list.
type reserveRun struct {
	direct bool // of a direct play itself, see directRange.spread
	first  int64
	began  time.Time
	next   atomic.Int64   // the block that is arriving
	cut    int64          // guarded by bmu
	fls    []*blockFlight // by offset from first; published ones are gone
}

func newReserveRun(first int64) *reserveRun {
	r := &reserveRun{first: first, began: time.Now(), cut: math.MaxInt64}
	r.next.Store(first)
	return r
}

// endReserveLocked ends the reserve before block at, which must not be the one
// arriving unless the producer itself calls. moved tells waiters to ask again
// at once: the block comes another way.
func (f *remoteFile) endReserveLocked(r *reserveRun, at int64, err error, moved bool) {
	for idx := at; idx < min(r.cut, r.first+int64(len(r.fls))); idx++ {
		fl := r.fls[idx-r.first]
		if f.flights[idx] == fl {
			f.unclaimLocked(idx)
		}
		fl.err, fl.moved = err, moved
		close(fl.done)
	}
	r.cut = min(r.cut, at)
}

// unclaimLocked removes a flight. A lane that has asked for the block takes its place.
func (f *remoteFile) unclaimLocked(idx int64) {
	if lane := f.flights[idx].lane; lane != nil {
		f.flights[idx] = lane
		return
	}
	delete(f.flights, idx)
}

// cutReserveLocked ends the reserve that holds block idx before it, if it has
// not arrived there.
func (f *remoteFile) cutReserveLocked(idx int64) {
	if fl := f.flights[idx]; fl != nil && fl.reserve != nil && fl.behind(idx) {
		f.endReserveLocked(fl.reserve, idx, errRunCancelled, true)
	}
}

// ended reports that the run stops before block idx. A long request keeps its
// connection only while nobody else needs one and it is not too slow for the
// film, which may show only now: after each plain part it gives way, and the
// reserve queues again for the next. While the server refuses requests it stays.
func (r *reserveRun) ended(f *remoteFile, idx int64) bool {
	part := max(1, int64(defaultMaxRunBytes)/f.e.block)
	giveWay := !r.direct && idx > r.first && (idx-r.first)%part == 0 && (f.connectionWanted() || f.slowConnections() && !f.isRateLimited())
	f.bmu.Lock()
	defer f.bmu.Unlock()
	if giveWay {
		f.endReserveLocked(r, idx, errRunCancelled, true)
	}
	return idx >= r.cut
}

// reservedLocked reports a block that a reserve holds, has not reached, and no
// lane has asked for. It may be on the disk all the same; only a caller without
// the lock can ask.
func (f *remoteFile) reservedLocked(idx int64) bool {
	fl := f.flights[idx]
	return fl != nil && fl.reserve != nil && fl.lane == nil && fl.behind(idx) &&
		!f.storedInMemoryLocked(idx)
}

// mayAsk waits until the lanes that l follows have an answer. It reports
// whether the server takes requests.
func (l *directLane) mayAsk(ctx context.Context) bool {
	if l == nil || l.follows == nil {
		return true
	}
	select {
	case <-l.follows.settled:
		return l.follows.accepted
	case <-ctx.Done():
		return false
	}
}

// withdrawLaneLocked forgets a lane's request for a reserved block.
func (f *remoteFile) withdrawLaneLocked(idx int64, lane *blockFlight) {
	if fl := f.flights[idx]; fl != nil && fl.lane == lane {
		fl.lane = nil
	}
}

type directLaneKey struct{}

// directLane is one request of a direct play for blocks that a reserve holds.
// All of it is guarded by bmu.
type directLane struct {
	group      *laneGroup
	first, end int64
	state      laneState
	near       bool       // the reserve brings its first block soon; set once
	follows    *laneGroup // asks only once these lanes are accepted
}

// newLaneLocked is a lane that asks for block idx, which a reserve holds.
func (f *remoteFile) newLaneLocked(group *laneGroup, idx int64) *directLane {
	lane := &directLane{group: group}
	if fl := f.flights[idx]; fl != nil && fl.reserve != nil {
		lane.near = f.reserveArrivalLocked(fl.reserve, idx) <= reserveReach
	}
	group.lanes = append(group.lanes, lane)
	return lane
}

// tellReserveWait is how long a reader waits for the reserve before the player
// is told (core.SourceWaits).
const tellReserveWait = 3 * time.Second

type laneState uint8

const (
	laneAsked laneState = iota
	laneAnswered
	laneRefused
)

// laneGroup holds the lanes of one refill, in file order.
type laneGroup struct {
	lanes []*directLane
	// Of a player who jumped ahead of his reserve: closed when the server has
	// answered all lanes, and whether it takes them. Then the reserve is of no
	// more use, and its connection is free for the lane that follows.
	settled  chan struct{}
	accepted bool
}

func newJumpGroup() *laneGroup { return &laneGroup{settled: make(chan struct{})} }

// answeredLocked notes a lane's answer. The reserve can only end once, and then
// brings nothing behind that place. So it ends when all lanes have an answer,
// before the first block from which on every lane is served.
func (l *directLane) answeredLocked(f *remoteFile, ok bool) {
	if l.state != laneAsked {
		return
	}
	l.state = laneRefused
	if ok {
		l.state = laneAnswered
	}
	lanes := l.group.lanes
	served := len(lanes)
	for i, lane := range lanes {
		if lane.state == laneAsked {
			return
		}
		if lane.state == laneRefused {
			served = len(lanes)
		} else if served == len(lanes) {
			served = i
		}
	}
	if l.group.settled != nil {
		if fl := f.flights[lanes[0].first]; served == 0 && fl != nil && fl.reserve != nil && fl.stopBatch != nil {
			f.retireBatchLocked(fl)
		}
		l.group.accepted = served == 0
		close(l.group.settled)
	}
	for _, lane := range lanes[served:] {
		for idx := lane.first; idx < lane.end; idx++ {
			if fl := f.flights[idx]; fl != nil && fl.lane != nil {
				f.cutReserveLocked(idx)
			}
		}
	}
}

// laneTakesLocked reports that a reserve holds blocks of [lo, hi) and will only
// come there later. One that is there already is this lane.
func (f *remoteFile) laneTakesLocked(lo, hi int64) bool {
	for idx := lo; idx < hi; idx++ {
		if fl := f.flights[idx]; fl != nil && fl.reserve != nil {
			return fl.reserve.next.Load() < lo
		}
	}
	return false
}

// While the server refuses new requests, a reserve that still delivers is worth
// more than a request of the reader's own, but only if it gets there soon.
const (
	reserveReach     = 10 * time.Second
	reserveReachSize = 4 << 20 // before the connection's speed is known
)

// reserveArrivalLocked estimates when the reserve reaches block idx.
func (f *remoteFile) reserveArrivalLocked(r *reserveRun, idx int64) time.Duration {
	next := r.next.Load()
	size := (idx - next + 1) * f.e.block
	speed := f.speedNowLocked()
	if speed <= 0 && next > r.first+1 {
		// Not measured yet, but this reserve shows it.
		speed = float64((next-r.first)*f.e.block) / time.Since(r.began).Seconds()
	}
	if speed <= 0 {
		if size <= reserveReachSize {
			return 0
		}
		return math.MaxInt64
	}
	return time.Duration(float64(size) / speed * float64(time.Second))
}

// reserveWait returns zero when the reader should wait for the reserve, else
// when it should ask again: once the reserve is near, or the server takes
// requests again. Until then another copy is better.
func (f *remoteFile) reserveWait(arrival time.Duration) time.Duration {
	if arrival <= reserveReach {
		return 0
	}
	wait := arrival - reserveReach
	p, _ := f.payload()
	if until, ok := mediaRefusedUntil(f.checkMediaPause(p.Provider, p.URL)); ok {
		wait = min(wait, until.Sub(f.e.now()))
	}
	if f.e.torBoxViewerPaused(p.Provider, p.URL) {
		wait = min(wait, f.e.torBoxMedia.viewerPause(p.URL).Sub(f.e.now()))
	}
	return max(wait, time.Millisecond)
}
