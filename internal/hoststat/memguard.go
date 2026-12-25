package hoststat

import (
	"log/slog"
	"runtime/debug"
	"runtime/metrics"
	"sync/atomic"
	"time"
)

// The soft memory limit paces the garbage collector. When the live heap
// itself grows close to the limit, the collector runs back to back and can
// take most of the machine's CPU while freeing almost nothing: a user saw
// ~750% CPU on 8 cores, almost all of it GC mark work, under a GOMEMLIMIT
// set just above a heap that had grown through the day. The guard watches
// the collector's CPU share and, for a limit Ether chose itself, raises the
// limit (never past the container or RAM ceiling) so memory pressure costs
// memory instead of every core. It also asks playback to retain less before
// the live heap reaches that point, including with an explicit GOMEMLIMIT.

const (
	// guardInterval is how often the guard samples the runtime.
	guardInterval = 30 * time.Second
	// thrashGCShare is the share of all CPU time spent in GC over one
	// interval that counts as thrashing. Healthy Ether runs well under 5%.
	thrashGCShare = 0.25
	// thrashLiveShare: the live heap must be at least this share of the
	// limit for GC load to be the limit's fault rather than allocation churn.
	thrashLiveShare = 0.75
)

// gcSample is one reading of the runtime's cumulative CPU counters and
// the live heap after the last collection.
type gcSample struct {
	gcCPU, totalCPU float64 // cumulative CPU-seconds
	live            uint64  // bytes
}

// guardDecision reports whether the interval between prev and cur was GC
// thrashing against limit, and the limit to raise to (0 = leave it). The
// raise gives the live heap room to double, at least 1.5x the old limit,
// capped at ceiling; ceiling 0 means unknown, so nothing is raised.
func guardDecision(prev, cur gcSample, limit, ceiling int64) (next int64, thrashing bool) {
	dt := cur.totalCPU - prev.totalCPU
	if limit <= 0 || dt <= 0 {
		return 0, false
	}
	share := (cur.gcCPU - prev.gcCPU) / dt
	if share < thrashGCShare || float64(cur.live) < thrashLiveShare*float64(limit) {
		return 0, false
	}
	if ceiling <= limit {
		return 0, true
	}
	next = max(limit+limit/2, int64(cur.live)*2)
	return min(next, ceiling), true
}

// memoryCeiling is the tightest known guard bound after reserves.
func memoryCeiling(cgroupLimit, physicalRAM uint64, swap swapAvailability) int64 {
	var container, host uint64
	if cgroupLimit > 0 && cgroupLimit < unlimitedSentinel {
		container = uint64(containerMemoryLimit(cgroupLimit, swap))
	}
	if physicalRAM > ramReserve {
		host = physicalRAM - ramReserve
	} else {
		host = physicalRAM
	}
	return int64(smallerMemoryBound(container, host))
}

var optionalMemoryPressure atomic.Bool

// MemoryPressure reports the memory guard's latest pressure assessment.
func MemoryPressure() bool { return optionalMemoryPressure.Load() }

// OptionalMemoryLimit lowers playback retention before the next heap target
// runs into the live heap. It never changes the user's GC configuration.
func OptionalMemoryLimit() int64 {
	limit := debug.SetMemoryLimit(-1)
	if MemoryPressure() {
		return limit / 2
	}
	return limit
}

func updateOptionalMemoryPressure(live uint64, limit int64) {
	if limit <= 0 {
		return
	}
	// Leave room for non-heap Go memory and for allocations between collections.
	// Hysteresis keeps optional retention from immediately rebuilding after a trim.
	switch {
	case live >= uint64(limit-limit/3):
		optionalMemoryPressure.Store(true)
	case live < uint64(limit/2):
		optionalMemoryPressure.Store(false)
	}
}

var guardMetrics = []string{
	"/cpu/classes/gc/total:cpu-seconds",
	"/cpu/classes/total:cpu-seconds",
	"/gc/heap/live:bytes",
}

func readGCSample() gcSample {
	s := make([]metrics.Sample, len(guardMetrics))
	for i, name := range guardMetrics {
		s[i].Name = name
	}
	metrics.Read(s)
	var out gcSample
	if s[0].Value.Kind() == metrics.KindFloat64 {
		out.gcCPU = s[0].Value.Float64()
	}
	if s[1].Value.Kind() == metrics.KindFloat64 {
		out.totalCPU = s[1].Value.Float64()
	}
	if s[2].Value.Kind() == metrics.KindUint64 {
		out.live = s[2].Value.Uint64()
	}
	return out
}

// watchMemoryLimit runs for the life of the process. adjustable is false
// when the limit came from GOMEMLIMIT: the runtime limit is then fixed.
func watchMemoryLimit(log *slog.Logger, adjustable bool, ceiling int64) {
	prev := readGCSample()
	pressureLimit := effectiveEncoderMemory().heapLimit
	warned := false
	const sampleInterval = 2 * time.Second
	nextCheck := time.Now().Add(guardInterval)
	t := time.NewTicker(sampleInterval)
	defer t.Stop()
	for now := range t.C {
		cur := readGCSample()
		encoderMemory.Lock()
		limit := debug.SetMemoryLimit(-1)
		pressureBound := limit
		if pressureLimit > 0 {
			pressureBound = min(limit, pressureLimit)
		}
		updateOptionalMemoryPressure(cur.live, pressureBound)
		if now.Before(nextCheck) {
			encoderMemory.Unlock()
			continue
		}
		nextCheck = now.Add(guardInterval)
		bound := ceiling
		reserved := len(encoderMemory.running) > 0
		if !adjustable || reserved {
			bound = 0
		}
		next, thrashing := guardDecision(prev, cur, limit, bound)
		prev = cur
		if next > 0 {
			debug.SetMemoryLimit(next)
		}
		encoderMemory.Unlock()
		switch {
		case !thrashing:
		case next > 0:
			log.Warn("memory limit raised: the garbage collector was using most of the CPU because the live heap is close to the limit",
				"live_mib", cur.live>>20, "old_limit_mib", limit>>20, "new_limit_mib", next>>20, "ceiling_mib", ceiling>>20)
		case !warned:
			warned = true
			hint := "the limit is already at the container/RAM ceiling"
			if reserved {
				hint = "memory is reserved for software video processing"
			} else if !adjustable {
				hint = "GOMEMLIMIT is set in the environment; raise or remove it"
			}
			log.Warn("garbage collector is using most of the CPU because the live heap is close to the memory limit",
				"live_mib", cur.live>>20, "limit_mib", limit>>20, "hint", hint)
		}
	}
}
