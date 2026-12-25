package store

import (
	"context"
	"sync"
	"time"
)

// Paced chunks.
//
// A chunk of online work holds the writer (SQLite) or its rows' locks
// (PostgreSQL) for as long as it takes, and every viewer write waits behind
// it. How many rows fit in a short hold depends on the disk, the machine and
// what each row costs, so a fixed number is either slow on a slow disk or
// needlessly small on a fast one. Each step of an online upgrade is paced
// instead: a chunk asks ChunkRows how many rows it may take, and the step
// sets the next answer from how long the last chunk held on.
//
// The answer starts small, grows by at most half again per chunk while
// chunks stay under chunkTarget, and falls in proportion as soon as one
// takes longer. It never exceeds the chunk's own ceiling, nor falls below
// chunkFloorRows. Outside an online upgrade (an offline Migrate, a new
// database) nothing waits behind the work, and ChunkRows is the ceiling.
//
// A step whose chunks change what they do part way through (gather, then
// write) names each part with ChunkPhaseRows: a row of one part says
// nothing about the cost of a row of the next, so each part has a pace of
// its own and starts small.

const (
	// chunkTarget is how long one chunk should hold on.
	chunkTarget = 150 * time.Millisecond
	// chunkStartRows is where a step starts, below any ceiling that matters.
	chunkStartRows = 64
	// chunkFloorRows keeps a step moving on the slowest disk.
	chunkFloorRows = 8
)

type chunkPaceKey struct{}

// chunkPace paces the chunks of one step.
type chunkPace struct {
	mu sync.Mutex
	// rows is the next chunk's row limit by phase ("" unless the chunks
	// name one); 0 until the phase's first chunk.
	rows map[string]int
	// asked is the limit the running chunk was given (the last ChunkRows),
	// and phase the phase it asked for.
	asked   int
	phase   string
	longest time.Duration
}

func withChunkPace(ctx context.Context, pace *chunkPace) context.Context {
	if pace == nil {
		return ctx
	}
	return context.WithValue(ctx, chunkPaceKey{}, pace)
}

// PaceChunks paces a loop of chunks that is no step of an online upgrade. A
// chunk run under the returned context asks ChunkRows as those do, and held
// takes how long it held on.
func PaceChunks(ctx context.Context) (paced context.Context, held func(time.Duration)) {
	pace := &chunkPace{}
	return withChunkPace(ctx, pace), pace.observe
}

// ChunkRows is how many rows the chunk running under ctx may read or write,
// at most ceiling.
func ChunkRows(ctx context.Context, ceiling int) int {
	return ChunkPhaseRows(ctx, "", ceiling)
}

// ChunkPhaseRows is ChunkRows for the part phase of a step's chunks.
func ChunkPhaseRows(ctx context.Context, phase string, ceiling int) int {
	pace, _ := ctx.Value(chunkPaceKey{}).(*chunkPace)
	if pace == nil || ceiling <= chunkFloorRows {
		return max(ceiling, 1)
	}
	pace.mu.Lock()
	defer pace.mu.Unlock()
	rows := pace.rows[phase]
	if rows == 0 {
		rows = chunkStartRows
	}
	rows = min(max(rows, chunkFloorRows), ceiling)
	pace.asked = max(pace.asked, rows)
	pace.phase = phase
	return rows
}

// observe sets the next chunk's limit from how long the last one held on.
func (p *chunkPace) observe(held time.Duration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.longest = max(p.longest, held)
	asked := p.asked
	p.asked = 0
	if asked == 0 {
		// The chunk asked for no limit: it is bounded by its own ceiling.
		return
	}
	next := asked + asked/2
	if held > 0 {
		next = min(next, int(int64(asked)*int64(chunkTarget)/int64(held)))
	}
	if p.rows == nil {
		p.rows = map[string]int{}
	}
	p.rows[p.phase] = max(next, chunkFloorRows)
}

// held is the longest a chunk of the step has held on.
func (p *chunkPace) held() time.Duration {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.longest
}
