package hoststat

import (
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	smallHostMemoryBudget = 2 << 30
	softwareEncoderMemory = 450 << 20
)

type encoderMemoryBudget struct {
	capacity  uint64
	heapLimit int64
}

var effectiveEncoderMemory = sync.OnceValue(func() encoderMemoryBudget {
	groups := memoryGroups("")
	cgroup, source := cgroupLimit(groups)
	budget := (MemoryCapacity{Physical: PhysicalMemory(), Cgroup: cgroup}).Effective()
	if budget == 0 || budget > smallHostMemoryBudget {
		return encoderMemoryBudget{capacity: budget}
	}
	meminfo, _ := os.ReadFile("/proc/meminfo")
	swap := cgroupSwap(groups, source, parseHostSwap(string(meminfo)))
	return encoderMemoryBudget{capacity: budget, heapLimit: containerMemoryLimit(budget, swap)}
})

// SmallMemoryHost reports whether the effective RAM or cgroup budget is known
// and at most 2 GiB.
func SmallMemoryHost() bool {
	budget := effectiveEncoderMemory().capacity
	return budget > 0 && budget <= smallHostMemoryBudget
}

// encoderGrowth is how long a new encoder may take to reach its full size.
// Until then its memory still looks free.
const encoderGrowth = 15 * time.Second

type softwareEncoder struct {
	started time.Time
	// measuring: Ether measures this server with it. It stops when somebody
	// plays.
	measuring bool
}

var encoderMemory struct {
	sync.Mutex
	running       map[*softwareEncoder]struct{}
	previousLimit int64
	adjusted      bool
}

// ReserveSoftwareEncoderMemory reserves memory for one software video encoder
// on a small host. The first always gets it, another one only when that much
// memory is free now. An encoder with which Ether measures the server (measuring)
// does not count as the first: nobody's film is refused for it. Release only
// once the encoder has exited.
func ReserveSoftwareEncoderMemory(measuring bool) (release func(), admitted bool) {
	if !SmallMemoryHost() {
		return nil, true
	}
	encoderMemory.Lock()
	defer encoderMemory.Unlock()
	inTheWay := false
	for other := range encoderMemory.running {
		inTheWay = inTheWay || measuring || !other.measuring
	}
	if inTheWay {
		needed := int64(softwareEncoderMemory)
		for other := range encoderMemory.running {
			if time.Since(other.started) < encoderGrowth {
				needed += softwareEncoderMemory
			}
		}
		if free, ok := freeEncoderMemory(); !ok || free < needed {
			return nil, false
		}
	} else if encoderMemory.running == nil {
		encoderMemory.running = make(map[*softwareEncoder]struct{})
	}
	encoder := &softwareEncoder{time.Now(), measuring}
	encoderMemory.running[encoder] = struct{}{}
	paceEncoderMemoryLocked()
	return sync.OnceFunc(func() {
		encoderMemory.Lock()
		defer encoderMemory.Unlock()
		delete(encoderMemory.running, encoder)
		paceEncoderMemoryLocked()
	}), true
}

// paceEncoderMemoryLocked leaves the running encoders' memory out of the
// collector's target, unless the owner set that target.
func paceEncoderMemoryLocked() {
	running := int64(len(encoderMemory.running))
	if encoderMemory.adjusted {
		debug.SetMemoryLimit(encoderMemory.previousLimit)
		encoderMemory.adjusted = false
	}
	if running == 0 || os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	encoderMemory.adjusted = true
	encoderMemory.previousLimit = debug.SetMemoryLimit(-1)
	base := min(encoderMemory.previousLimit, effectiveEncoderMemory().heapLimit)
	// Keep a usable target on hosts or explicit limits smaller than two reserves.
	debug.SetMemoryLimit(base - min(base/2, running*softwareEncoderMemory))
}

// freeEncoderMemory is what the host and every container limit leave now, or
// false when that is not known.
var freeEncoderMemory = func() (int64, bool) {
	reading, _ := newNativeNodeSampler(time.Now, "").Sample(context.Background())
	available := reading.HostMemoryAvailableBytes.Value
	if available == nil {
		return 0, false
	}
	return freeGroupMemory(memoryGroups(""), int64(*available))
}

func freeGroupMemory(groups []cacheMemoryGroup, free int64) (int64, bool) {
	for _, group := range groups {
		number := func(file string) (int64, bool) {
			raw, err := os.ReadFile(filepath.Join(group.dir, file))
			n, parseErr := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
			return n, err == nil && parseErr == nil
		}
		if raw, err := os.ReadFile(filepath.Join(group.dir, group.limit)); err == nil && strings.TrimSpace(string(raw)) == "max" {
			continue
		}
		limit, limited := number(group.limit)
		used, measured := number(group.current)
		if !limited || !measured {
			return 0, false
		}
		// Files read lately count against the limit, but the system drops
		// them as soon as memory is needed.
		stat, _ := os.ReadFile(filepath.Join(group.dir, "memory.stat"))
		for line := range strings.Lines(string(stat)) {
			name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
			if name == "inactive_file" && group.current == "memory.current" || name == "total_inactive_file" {
				n, _ := strconv.ParseInt(value, 10, 64)
				used -= n
			}
		}
		free = min(free, limit-used)
	}
	return free, true
}
