// Package segcache is Ether's on-disk cache of decoded Usenet segments. It
// is a disk budget with segment-granular LRU eviction, pinning and a
// protection callback, not a library: the stream engine stores segments here
// so rewatches, seeks and the next episode are instant.
//
// Concurrency model: a single mutex guards the in-memory index (O(1) map
// lookups plus an intrusive LRU list); segment file IO happens outside it.
// Per-key striped RW locks order the file-level operations on one key: Get
// reads under the read lock, while the rename of a Put and the unlink of an
// eviction/Remove run under the write lock and re-check the index, so an
// eviction never deletes a newer file put concurrently and a reader never
// observes a file being replaced underneath it.
//
// A single background worker starts evicting segments at
// the 95% high watermark and evicts down to the 90% low watermark. If writers
// outrun the worker past 110% of budget, Put drops the oldest unprotected
// entries from the in-memory index and queues their files for the background
// worker to unlink.
//
// With a file pool attached, writes reserve space against all retained media
// before IO. Pinned releases and active file readers survive pool pressure.
// A segment larger than the whole budget is rejected by Put with ErrTooLarge.
package segcache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	numStripes         = 256
	defaultTouchEvery  = time.Minute
	defaultProtectTTL  = 5 * time.Second
	overBudgetLogEvery = time.Minute

	evictHighPct = 95  // background worker starts evicting at 95% of budget
	evictLowPct  = 90  // background worker evicts down to 90% of budget
	evictHardPct = 110 // Put drops oldest entries in-memory above 110% of budget
)

var (
	// ErrTooLarge is returned by Put for a segment bigger than the whole budget.
	ErrTooLarge = errors.New("segcache: segment larger than cache budget")
	// ErrClosed is returned by mutating calls after Close.
	ErrClosed = errors.New("segcache: cache closed")
)

type protSnapshot struct {
	set map[string]bool
	at  time.Time
	gen uint64
}

// Cache implements core.SegmentCache.
type Cache struct {
	// Disk-usage and live-protection callbacks may query Usage while the
	// file store's allocation lock is held.
	poolUsage       atomic.Pointer[int64]
	files           FilePool   // protected by mu
	segmentReserved int64      // local segments still being written
	indexMu         sync.Mutex // serializes initial local disk accounting
	indexed         atomic.Bool
	ownerMu         sync.RWMutex // orders owner clearing against writes and new pins
	blockCheck      func(string) bool

	passThrough bool
	shared      *sharedCache
	dir         string
	dataDir     string
	logger      *slog.Logger
	seed        maphash.Seed
	stripes     [numStripes]sync.RWMutex

	mu                 sync.Mutex // guards everything below up to saveMu
	closed             bool
	budget             int64
	used               int64
	segCount           int
	rels               map[string]*release
	pins               map[string]map[string]struct{}
	lru                lruList  // evictable candidates, head = most recent
	parked             lruList  // entries found pinned/protected during eviction
	parkDirty          bool     // protection may have shrunk; merge parked back into lru
	pendingUnlinks     []*entry // entries dropped in Put awaiting background unlink
	pendingUnlinkBytes int64    // queued unlinks counted by disk-floor admission
	roomUnlinkBytes    int64    // all dropped bytes not yet confirmed gone from disk
	floorEnabled       bool
	floorOKSnap        bool
	floorCapSnap       int64
	floorAtNs          int64
	beforeUnlink       func() // tests: runs between victim selection and file unlinks
	lastOverLog        time.Time
	policy             Policy
	metrics            Metrics

	saveMu     sync.Mutex // serialises pins.json writes
	pinLogMu   sync.Mutex
	lastPinLog time.Time

	// pinNote asks the writer to publish the current pin set. The play path
	// updates memory and returns; the file catches up, and Close publishes
	// whatever memory holds so a restart still sees the last set.
	pinNote chan struct{}
	pinStop chan struct{}
	pinDone chan struct{}
	pinOnce sync.Once
	pinErr  error // final flush result, published by pinOnce

	// Background eviction worker: signaled non-blockingly by Put when usage
	// reaches the high watermark (or exceeds the hard cap / floor).
	evictNote      chan struct{}
	evictStop      chan struct{}
	evictDone      chan struct{}
	evictStartOnce sync.Once
	evictStopOnce  sync.Once
	evictReq       atomic.Uint64
	evictWaitMu    sync.Mutex
	evictWaitCond  *sync.Cond
	evictDoneSeq   uint64

	expMu      sync.Mutex
	expCond    *sync.Cond
	expPending map[string][]byte
	expActive  map[string][]byte // the batch being written; never changed
	expWriting bool
	expClosed  bool // Close ran: later metadata writes are dropped

	evictMu       sync.Mutex // serialises passes that free space; taken before floorMu
	floorMu       sync.Mutex // guards diskFn and floor; taken before mu
	diskFn        DiskUsageFunc
	fileDiskFn    DiskUsageFunc
	floor         floorStat
	measuredFloor diskLimit // last admission sample, a hint for playback planning

	// AdmissibleRoom (room.go). room is published under mu from the figures
	// it reads; fileAccounted (the whole-file bytes the last admission saw,
	// with what it admitted), filesKnown (it is from the current file pool)
	// and the two independent measurement failures are guarded by mu. A
	// failure hides the room without changing UsageLimit.
	room            atomic.Int64
	playbackLimit   atomic.Int64 // UsageLimit snapshot for progress reports
	fileAccounted   int64
	filesKnown      bool
	admissionFailed bool
	floorFailed     bool

	protMu     sync.Mutex
	protFn     func() map[string]bool
	protSet    map[string]bool
	protAt     time.Time
	protValid  bool
	protGen    atomic.Uint64
	protShrank atomic.Bool
	hasProtFn  atomic.Bool
	protSnap   atomic.Pointer[protSnapshot]

	// Tunables, overridden by tests.
	now        func() time.Time
	touchEvery time.Duration
	protectTTL time.Duration

	ev cacheEventState
}

var _ core.SegmentCache = (*Cache)(nil)

// release is the index record of one release directory. id and dir are
// immutable; the rest is guarded by Cache.mu except as noted.
type release struct {
	id               string
	dir              string
	segs             map[int]*entry
	head, tail       *entry
	bytes            int64
	lastUsed         int64
	deleting         map[int]int // count of in-flight unlinks per key; never rediscover before unlink completes
	unlinkGeneration uint64      // detects unlinks during an unlocked stat
	users            int         // callers holding the record across unlocked I/O
	historyLoaded    bool
	metaOK           bool // directory and release.json exist on disk
	// dirMu serializes writing release.json: concurrent Puts for a new
	// release would otherwise race their atomic renames onto the same
	// file, which Windows refuses ("Access is denied").
	dirMu sync.Mutex
	// metaMu serializes changes of experience. A Play takes it, so nobody
	// writes to the disk under it.
	metaMu     sync.Mutex
	experience experience
}

// ReleaseUsage describes one release in the cache, for the admin UI.
type ReleaseUsage struct {
	ReleaseID  string
	Bytes      int64
	Segments   int
	LastUsed   time.Time
	Pins       []string
	Title      string
	Size       int64
	Plays      int
	LastPlayed time.Time

	// Parsed provenance, rendered into Reason once retention is known.
	file      string
	source    string
	indexer   string
	origin    string
	ratingKey core.RatingKey
	cachedAt  time.Time
	causes    []core.CacheCause

	Reason *ReleaseReason `json:"reason,omitempty"`
}

// Open opens (creating) a cache rooted at dir with a byte budget (<=0 means
// unlimited). Existing entries are discovered on access; Run accounts for the
// remaining disk contents after listening. logger may be nil (slog.Default()).
func Open(dir string, budget int64, logger *slog.Logger) (*Cache, error) {
	return openLocal(dir, budget, logger, time.Now)
}

// OpenPassThrough provides the segment-cache interface without a disk backend.
func OpenPassThrough(dir string, logger *slog.Logger) *Cache {
	if logger == nil {
		logger = slog.Default()
	}
	return &Cache{
		dir: dir, logger: logger.With("component", "segcache"), seed: maphash.MakeSeed(),
		now: time.Now, passThrough: true, policy: Policy{Mode: "off"},
	}
}

// HasDiskBackend reports whether the cache opened a disk backend.
func (c *Cache) HasDiskBackend() bool {
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			return !fallback.passThrough
		}
	}
	return !c.passThrough
}

func openLocal(dir string, budget int64, logger *slog.Logger, now func() time.Time) (*Cache, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if dir == "" {
		return nil, errors.New("segcache: open: empty directory")
	}
	c := &Cache{
		dir:        dir,
		dataDir:    filepath.Join(dir, dataDirName),
		logger:     logger.With("component", "segcache"),
		seed:       maphash.MakeSeed(),
		budget:     max(budget, 0),
		rels:       make(map[string]*release),
		pins:       make(map[string]map[string]struct{}),
		now:        now,
		touchEvery: defaultTouchEvery,
		protectTTL: defaultProtectTTL,
		pinNote:    make(chan struct{}, 1),
		pinStop:    make(chan struct{}),
		pinDone:    make(chan struct{}),
	}
	if err := os.MkdirAll(c.dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("segcache: open %s: %w", dir, err)
	}
	if err := c.loadPins(); err != nil {
		return nil, err
	}

	c.expCond = sync.NewCond(&c.expMu)
	c.publishRoomLocked()
	c.initEvictWorker(true)
	go c.writePinsLoop()
	used, b := c.Usage()
	c.logger.Info("segment cache opened", "dir", dir, "segments", c.segCountSafe(),
		"used", used, "budget", b)
	return c, nil
}

func (c *Cache) segCountSafe() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.segCount
}

// Get returns the cached payload (a fresh buffer owned by the caller) and marks it as
// recently used. A missing, vanished or corrupt file is a miss.
func (c *Cache) Get(releaseID string, segment int) ([]byte, bool) {
	return c.GetContext(context.Background(), releaseID, segment)
}

// GetContext stops shared index lookups when the requesting read is canceled.
func (c *Cache) GetContext(ctx context.Context, releaseID string, segment int) ([]byte, bool) {
	if ctx.Err() != nil {
		return nil, false
	}
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			return fallback.GetContext(ctx, releaseID, segment)
		}
		return c.shared.get(ctx, releaseID, segment)
	}
	st := c.stripe(releaseID, segment)
	st.RLock()
	defer st.RUnlock()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, false
	}
	r := c.discoverLocked(ctx, releaseID, segment)
	if r == nil {
		c.metrics.Misses++
		c.mu.Unlock()
		return nil, false
	}
	e := r.segs[segment]
	if e == nil {
		c.metrics.Misses++
		c.mu.Unlock()
		return nil, false
	}
	size := e.size
	c.mu.Unlock()

	path := filepath.Join(r.dir, segName(segment))
	data, err := readSegment(path, size)
	if ctx.Err() != nil {
		return nil, false
	}
	if err != nil {
		// Holding the stripe read lock excludes our own renames/unlinks of this
		// key. Keep the index and file when the read failed without evidence
		// that the segment vanished or is corrupt.
		c.mu.Lock()
		c.metrics.Misses++
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errCorrupt) {
			c.mu.Unlock()
			return nil, false
		}
		dropped := r.segs[segment] == e
		if dropped {
			c.dropLocked(e)
		}
		c.mu.Unlock()
		gone := errors.Is(err, fs.ErrNotExist)
		if gone {
			c.logger.Warn("cached segment vanished from disk", "release", releaseID, "segment", segment)
		} else {
			c.logger.Warn("dropping corrupt cached segment", "release", releaseID,
				"segment", segment, "err", err)
			rerr := os.Remove(path)
			gone = rerr == nil || errors.Is(rerr, fs.ErrNotExist)
			if !gone {
				c.logger.Warn("remove corrupt segment", "path", path, "err", rerr)
			}
		}
		if dropped {
			c.mu.Lock()
			c.finishDroppedLocked(e, gone)
			c.mu.Unlock()
		}
		return nil, false
	}

	now := c.now()
	nowNs := now.UnixNano()
	touch := false
	c.mu.Lock()
	c.metrics.Hits++
	c.metrics.ServedBytes += int64(len(data))
	if r.segs[segment] == e { // may have been evicted while we read; data is still valid
		e.unverified = false
		c.listOf(e).remove(e)
		e.parked = false
		c.lru.pushFront(e)
		r.removeEntry(e)
		r.pushEntry(e)
		e.lastUsed = nowNs
		r.lastUsed = max(r.lastUsed, nowNs)
		if time.Duration(nowNs-e.touched) >= c.touchEvery {
			e.touched = nowNs
			touch = true
		}
	}
	c.mu.Unlock()
	if touch {
		if err := os.Chtimes(path, now, now); err != nil && !errors.Is(err, fs.ErrNotExist) {
			c.logger.Debug("touch segment", "path", path, "err", err)
		}
	}
	return data, true
}

// Peek returns the first n payload bytes of a cached segment and its
// payload size, reading only the header and that prefix: no checksum, no
// recency update, no mtime touch. It answers "is this block still on disk,
// and whose is it" for preload verification, which used Get and so read
// and checksummed every cached block of every shelved title on each pass
// (gigabytes of garbage an hour on an idle server). A damaged payload is
// still caught by Get when the block is actually read.
func (c *Cache) Peek(releaseID string, segment, n int) ([]byte, int64, bool) {
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			return fallback.Peek(releaseID, segment, n)
		}
		return c.shared.peek(releaseID, segment, n)
	}
	st := c.stripe(releaseID, segment)
	st.RLock()
	defer st.RUnlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, 0, false
	}
	r := c.discoverLocked(context.Background(), releaseID, segment)
	var e *entry
	if r != nil {
		e = r.segs[segment]
	}
	if e == nil {
		c.mu.Unlock()
		return nil, 0, false
	}
	size, dir, unverified := e.size, r.dir, e.unverified
	c.mu.Unlock()
	path := filepath.Join(dir, segName(segment))
	prefix, err := peekSegment(path, size, n)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errCorrupt) {
			return nil, 0, false
		}
		c.mu.Lock()
		dropped := r.segs[segment] == e
		if dropped {
			c.dropLocked(e)
		}
		c.mu.Unlock()
		gone := errors.Is(err, fs.ErrNotExist)
		if !gone {
			rerr := os.Remove(path)
			gone = rerr == nil || errors.Is(rerr, fs.ErrNotExist)
		}
		if dropped {
			c.mu.Lock()
			c.finishDroppedLocked(e, gone)
			c.mu.Unlock()
		}
		return nil, 0, false
	}
	if unverified {
		c.mu.Lock()
		e.unverified = false
		c.mu.Unlock()
	}
	return prefix, size, true
}

// Has reports whether the segment exists, discovering one disk entry if needed.
func (c *Cache) Has(releaseID string, segment int) bool {
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			return fallback.Has(releaseID, segment)
		}
		return c.shared.has(releaseID, segment)
	}
	st := c.stripe(releaseID, segment)
	st.RLock()
	c.mu.Lock()
	r := c.discoverLocked(context.Background(), releaseID, segment)
	present := r != nil && r.segs[segment] != nil
	unverified := present && r.segs[segment].unverified
	c.mu.Unlock()
	st.RUnlock()
	if unverified {
		_, _, present = c.Peek(releaseID, segment, 0)
	}
	return present
}

// HasIndexedSegment reports validated local cache coverage without disk
// discovery or a query to the shared cache.
func (c *Cache) HasIndexedSegment(releaseID string, segment int) bool {
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			return fallback.HasIndexedSegment(releaseID, segment)
		}
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.rels[releaseID]; !c.closed && !c.passThrough && r != nil {
		if e := r.segs[segment]; e != nil {
			return !e.unverified
		}
	}
	return false
}

// Listed reports whether the local index holds the segment. It reads neither
// the disk nor the shared cache's database, so a file that was damaged or
// removed behind Ether's back still counts until it is read.
func (c *Cache) Listed(releaseID string, segment int) bool {
	if c.shared != nil {
		fallback := c.shared.localFallback()
		return fallback != nil && fallback.Listed(releaseID, segment)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.rels[releaseID]
	return !c.closed && !c.passThrough && r != nil && r.segs[segment] != nil
}

// Put stores (or replaces) a segment crash-safely (temp file + rename) and
// signals the background eviction worker when usage reaches the high watermark.
// A payload larger than the whole budget is rejected with ErrTooLarge and
// nothing is stored. With plugin media attached, admission may reclaim eligible
// media before writing the segment.
func (c *Cache) Put(releaseID string, segment int, data []byte) error {
	return c.PutParts(releaseID, segment, nil, data)
}

// PutParts stores head followed by data as one segment. The stored file is
// the one Put would write for their concatenation. Both slices are written
// out before PutParts returns and neither is kept.
func (c *Cache) PutParts(releaseID string, segment int, head, data []byte) error {
	size := int64(len(head)) + int64(len(data))
	c.ownerMu.RLock()
	defer c.ownerMu.RUnlock()
	if c.blockCheck != nil && c.blockCheck(releaseID) {
		return nil // playback may continue without retaining blocked bytes
	}
	if err := validKey(releaseID, segment); err != nil {
		return err
	}
	c.mu.Lock()
	pool, off, closed := c.files, c.policy.Mode == "off", c.closed
	c.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if off {
		return nil
	}
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			return fallback.PutParts(releaseID, segment, head, data)
		}
	}
	lease := ""
	if pool != nil || (c.shared != nil && c.shared.smb != nil) {
		var err error
		lease, err = c.reserveSegment(pool, size)
		if err != nil {
			return err
		}
	}
	if c.shared != nil {
		return c.shared.put(releaseID, segment, head, data, lease)
	}
	reserved := pool != nil
	if reserved {
		defer func() {
			if reserved {
				c.endReservation("", size)
			}
		}()
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	if c.policy.Mode == "off" {
		c.mu.Unlock()
		return nil
	}
	if c.budget > 0 && size > c.budget {
		b := c.budget
		c.mu.Unlock()
		return fmt.Errorf("segcache: put %q segment %d (%d bytes, budget %d): %w",
			releaseID, segment, size, b, ErrTooLarge)
	}
	r := c.releaseLocked(releaseID)
	r.users++
	defer c.releaseUse(r)
	metaOK := r.metaOK
	c.mu.Unlock()

	if !metaOK {
		if err := c.ensureReleaseDir(r, false); err != nil {
			return fmt.Errorf("segcache: put %q segment %d: %w", releaseID, segment, err)
		}
	}
	tmp, err := writeSegmentTemp(r.dir, segment, head, data)
	if errors.Is(err, fs.ErrNotExist) {
		// The release directory was removed behind our back; recreate it once.
		if err = c.ensureReleaseDir(r, true); err == nil {
			tmp, err = writeSegmentTemp(r.dir, segment, head, data)
		}
	}
	if err != nil {
		return fmt.Errorf("segcache: put %q segment %d: write: %w", releaseID, segment, err)
	}

	final := filepath.Join(r.dir, segName(segment))
	st := c.stripe(releaseID, segment)
	st.Lock()
	if err := os.Rename(tmp, final); err != nil {
		st.Unlock()
		_ = os.Remove(tmp)
		return fmt.Errorf("segcache: put %q segment %d: rename: %w", releaseID, segment, err)
	}
	nowNs := c.now().UnixNano()
	var pending pendingCacheEvents
	c.mu.Lock()
	c.insertLocked(r, segment, size, nowNs)
	if reserved {
		c.segmentReserved -= size
		reserved = false
		c.publishRoomLocked()
	}
	c.checkBudgetTransitionLocked(&pending)
	overHard := c.overHardBudgetLocked()
	wake := overHard || c.shouldWakeEvictLocked(nowNs)
	c.mu.Unlock()
	st.Unlock()
	c.publishPendingEvents(pending)

	if overHard && pool == nil {
		c.dropOverHardBudget()
	}
	if wake {
		c.signalEvict()
	}
	return nil
}

// Pin protects every segment of a release while at least one pin applies.
// For a local cache, success means the pin is active in memory. The manifest
// is saved asynchronously, and Close reports the result of the final save.
// Shared SQLite playback pins are active locally before their database write.
func (c *Cache) Pin(releaseID string, reason string) error {
	if c.passThrough {
		return nil
	}
	c.ownerMu.RLock()
	defer c.ownerMu.RUnlock()
	if c.shared != nil {
		return c.shared.pin(releaseID, reason, true)
	}
	if releaseID == "" || reason == "" {
		return errors.New("segcache: pin: empty release id or reason")
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	set := c.pins[releaseID]
	if set == nil {
		set = make(map[string]struct{})
		c.pins[releaseID] = set
	}
	if _, ok := set[reason]; ok {
		c.mu.Unlock()
		return nil
	}
	set[reason] = struct{}{}
	c.mu.Unlock()
	c.notePins()
	return nil
}

// Unpin removes one pin reason. When the last reason goes the release becomes
// evictable again and the cache is evicted down to budget immediately.
func (c *Cache) Unpin(releaseID, reason string) error {
	return c.unpin(releaseID, reason, true)
}

func (c *Cache) unpin(releaseID, reason string, evict bool) error {
	if c.shared != nil {
		return c.shared.pin(releaseID, reason, false)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	set := c.pins[releaseID]
	if _, ok := set[reason]; !ok {
		c.mu.Unlock()
		return nil
	}
	delete(set, reason)
	if len(set) == 0 {
		delete(c.pins, releaseID)
		c.reapReleaseLocked(c.rels[releaseID])
		c.parkDirty = true
	}
	c.mu.Unlock()
	c.notePins()
	if evict {
		c.evict()
	}
	return nil
}

// Pins returns a copy: releaseID -> sorted pin reasons.
func (c *Cache) Pins() map[string][]string {
	if c.shared != nil {
		return c.shared.pins()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pinsSnapshotLocked()
}

// Usage returns the payload bytes stored and the budget (0 = unlimited).
func (c *Cache) Usage() (used, budget int64) {
	c.mu.Lock()
	files := c.files
	used, budget = c.used, c.budget
	c.mu.Unlock()
	if c.shared != nil {
		used, budget = c.shared.usage()
	}
	if files != nil {
		if retained := c.poolUsage.Load(); retained != nil {
			return used + *retained, budget
		}
		retained, _, err := files.FileUsage()
		if err == nil {
			used += retained
		}
	}
	return used, budget
}

// SegmentUsage excludes whole-file inventory. On a local cache it reads
// only the counters already populated by startup accounting and writes.
func (c *Cache) SegmentUsage() (used, budget int64) {
	if c.shared != nil {
		return c.shared.usage()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used, c.budget
}

// AccountingPending reports whether a local volume has finished its
// initial accounting pass.
func (c *Cache) AccountingPending() bool {
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			return fallback.AccountingPending()
		}
		return false
	}
	return !c.passThrough && !c.indexed.Load()
}

// UsageLimit is the most the cache may hold right now: the budget, or the
// free-space floor's last measured cap when that is lower. -1 means
// unbounded; 0 means the policy retains no media bytes (mode off).
func (c *Cache) UsageLimit() int64 {
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			return fallback.UsageLimit()
		}
	}
	c.floorMu.Lock()
	floorCap, floorOK := c.floor.cap, c.floor.ok
	c.floorMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usageLimitLocked(floorCap, floorOK)
}

func (c *Cache) usageLimitLocked(floorCap int64, floorOK bool) int64 {
	if c.policy.Mode == "off" {
		return 0
	}
	if sample := c.measuredFloor; sample.valid {
		return usageLimit(c.budget, max(sample.bytes, 0), true)
	}
	return usageLimit(c.budget, floorCap, floorOK)
}

// ReleaseBytes reports how many bytes of a release are currently cached.
func (c *Cache) ReleaseBytes(releaseID string) int64 {
	if c.shared != nil {
		return c.shared.releaseBytes(releaseID)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.rels[releaseID]; r != nil {
		return r.bytes
	}
	return 0
}

// ReleaseCached reports, from memory, whether any segment of releaseID is
// cached. known is false when the answer could be wrong: before a local
// cache finishes its startup disk accounting, and always for a shared cache,
// whose index lives in the database (callers on a read path must not query
// it per release).
func (c *Cache) ReleaseCached(releaseID string) (cached, known bool) {
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			return fallback.ReleaseCached(releaseID)
		}
		return false, false
	}
	if !c.indexed.Load() {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false, false
	}
	r := c.rels[releaseID]
	return r != nil && r.bytes > 0, true
}

const livePlaybackPin = "playback:live"

// ActiveCachedReleases reports candidate releases with cached segments and a
// live playback pin on this node. The shared index is not needed for this hint.
func (c *Cache) ActiveCachedReleases(ids []string) map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.policy.Mode == "off" {
		return nil
	}
	active := make(map[string]bool)
	for _, id := range ids {
		if c.shared != nil {
			if c.shared.liveSegments[id] {
				active[id] = true
			}
		} else if _, live := c.pins[id][livePlaybackPin]; live {
			if r := c.rels[id]; r != nil && r.bytes > 0 {
				active[id] = true
			}
		}
	}
	return active
}

// ReleaseCacheStates looks up only the releases in the current decision. Before
// the local startup scan finishes, its records may contain only some segments.
func (c *Cache) ReleaseCacheStates(ctx context.Context, ids []string) map[string]core.ReleaseCacheState {
	if len(ids) == 0 {
		return nil
	}
	if c.shared != nil {
		readCtx, cancel := context.WithTimeout(ctx, 75*time.Millisecond)
		defer cancel()
		return c.shared.releaseCacheStates(readCtx, ids)
	}
	out := make(map[string]core.ReleaseCacheState, len(ids))
	c.mu.Lock()
	indexed := c.indexed.Load()
	if indexed {
		for _, id := range ids {
			if r := c.rels[id]; r != nil && r.bytes > 0 {
				out[id] = core.ReleaseCacheState{Bytes: r.bytes, Size: r.experience.Size, LastPlayed: r.experience.LastPlayed}
			}
		}
	}
	c.mu.Unlock()
	if indexed {
		return out
	}

	readCtx, cancel := context.WithTimeout(ctx, 75*time.Millisecond)
	defer cancel()
	for _, id := range ids {
		if readCtx.Err() != nil {
			return nil // Tier 1 requires a complete comparison of the candidates.
		}
		if state := c.peekReleaseDisk(readCtx, id); state.Bytes > 0 {
			out[id] = state
		}
	}
	if readCtx.Err() != nil {
		return nil
	}
	return out
}

func (c *Cache) peekReleaseDisk(ctx context.Context, id string) core.ReleaseCacheState {
	if id == "" || c.dataDir == "" {
		return core.ReleaseCacheState{}
	}
	dir := filepath.Join(c.dataDir, releaseDirRel(id))
	if stored, err := readReleaseMeta(dir); err != nil || stored != id {
		return core.ReleaseCacheState{}
	}
	f, err := os.Open(dir)
	if err != nil {
		return core.ReleaseCacheState{}
	}
	defer f.Close()
	var bytes int64
	for ctx.Err() == nil {
		entries, err := f.ReadDir(32)
		for _, de := range entries {
			if ctx.Err() != nil {
				return core.ReleaseCacheState{}
			}
			if _, ok := parseSegName(de.Name()); !ok || !de.Type().IsRegular() {
				continue
			}
			if info, err := de.Info(); err == nil && info.Size() >= headerSize {
				bytes += info.Size() - headerSize
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return core.ReleaseCacheState{}
		}
	}
	var history experience
	if b, err := os.ReadFile(filepath.Join(dir, "experience.json")); err == nil {
		_ = json.Unmarshal(b, &history)
	}
	return core.ReleaseCacheState{Bytes: bytes, Size: history.Size, LastPlayed: history.LastPlayed}
}

// SetBudget changes the budget (<=0 = unlimited) and evicts immediately if
// the cache is now over it.
func (c *Cache) SetBudget(budget int64) {
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			fallback.SetBudget(budget)
		}
	}
	var pending pendingCacheEvents
	c.mu.Lock()
	c.budget = max(budget, 0)
	c.publishRoomLocked()
	c.checkBudgetTransitionLocked(&pending)
	c.mu.Unlock()
	c.publishPendingEvents(pending)
	c.evict()
}

// Protect registers a callback returning release IDs that must not be
// evicted right now. Background eviction caches its result for a few
// seconds. Explicit clears refresh it. A nil fn clears it. fn must not
// call Protect.
func (c *Cache) Protect(fn func() map[string]bool) {
	c.protMu.Lock()
	c.protFn = fn
	c.protSet = nil
	c.protValid = false
	c.protGen.Add(1)
	c.hasProtFn.Store(fn != nil)
	c.protSnap.Store(nil)
	c.protMu.Unlock()
	c.mu.Lock()
	c.parkDirty = true
	c.mu.Unlock()
	c.evict()
}

// Remove drops all segments of a release from the index and disk. Pins are
// kept.
func (c *Cache) Remove(releaseID string) error {
	if c.passThrough {
		return nil
	}
	if c.shared != nil {
		return c.shared.remove(releaseID)
	}
	c.evictMu.Lock() // a floor measurement must not see these bytes half-freed
	defer c.evictMu.Unlock()
	c.drainPendingUnlinks()
	if validKey(releaseID, 0) != nil {
		return nil
	}
	dir := filepath.Join(c.dataDir, releaseDirRel(releaseID))
	if entries, err := os.ReadDir(dir); err == nil {
		for _, de := range entries {
			seg, ok := parseSegName(de.Name())
			if !ok || de.IsDir() {
				continue
			}
			st := c.stripe(releaseID, seg)
			st.RLock()
			c.mu.Lock()
			c.discoverLocked(context.Background(), releaseID, seg)
			c.mu.Unlock()
			st.RUnlock()
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	r := c.rels[releaseID]
	if r == nil {
		c.mu.Unlock()
		return nil
	}
	victims := make([]*entry, 0, len(r.segs))
	for _, e := range r.segs {
		victims = append(victims, e)
	}
	for _, e := range victims {
		c.dropLocked(e)
	}
	var pending pendingCacheEvents
	c.checkBudgetTransitionLocked(&pending)
	c.mu.Unlock()
	c.publishPendingEvents(pending)
	if err := c.deleteFiles(victims, false); err != nil {
		return fmt.Errorf("segcache: remove %q: %w", releaseID, err)
	}
	return nil
}

// ReleaseDetail summarizes the cached segment spans for one release. It touches
// only that release's in-memory index (or indexed rows on a shared pool).
func (c *Cache) ReleaseDetail(releaseID string) (ReleaseDetail, bool) {
	if releaseID == "" {
		return ReleaseDetail{}, false
	}
	if c.shared != nil {
		return c.shared.releaseDetail(releaseID)
	}
	c.mu.Lock()
	r := c.rels[releaseID]
	if r == nil || (len(r.segs) == 0 && len(c.pins[releaseID]) == 0) {
		c.mu.Unlock()
		return ReleaseDetail{}, false
	}
	keys := make([]int, 0, len(r.segs))
	var earliestNs int64
	for seg, e := range r.segs {
		keys = append(keys, seg)
		ts := e.touched
		if ts <= 0 || (e.lastUsed > 0 && e.lastUsed < ts) {
			ts = e.lastUsed
		}
		if ts > 0 && (earliestNs == 0 || ts < earliestNs) {
			earliestNs = ts
		}
	}
	bytes, size := r.bytes, r.experience.Size
	first := earliestTime(r.experience.CachedAt, r.experience.Causes)
	c.mu.Unlock()
	if earliestNs > 0 {
		t := time.Unix(0, earliestNs)
		if first.IsZero() || t.Before(first) {
			first = t
		}
	}
	slices.Sort(keys)
	return buildReleaseDetail(releaseID, keys, bytes, size, first), true
}

// Releases lists every release that has cached segments or pins, most
// recently used first.
func (c *Cache) Releases() []ReleaseUsage {
	if c.shared != nil {
		return c.shared.releases()
	}
	c.mu.Lock()
	out := make([]ReleaseUsage, 0, len(c.rels))
	seen := make(map[string]bool, len(c.rels))
	for id, r := range c.rels {
		if len(r.segs) == 0 && len(c.pins[id]) == 0 {
			continue
		}
		seen[id] = true
		u := ReleaseUsage{Title: r.experience.Title, Size: r.experience.Size, Plays: r.experience.Plays, LastPlayed: r.experience.LastPlayed, ReleaseID: id, Bytes: r.bytes, Segments: len(r.segs), Pins: sortedReasons(c.pins[id]), file: r.experience.File, source: r.experience.Source, indexer: r.experience.Indexer, origin: r.experience.Origin, ratingKey: r.experience.RatingKey, cachedAt: r.experience.CachedAt, causes: append([]core.CacheCause(nil), r.experience.Causes...)}
		if r.lastUsed > 0 {
			u.LastUsed = time.Unix(0, r.lastUsed)
		}
		u.Reason = reasonFor(&u, c.policy, c.now())
		out = append(out, u)
	}
	for id, set := range c.pins {
		if !seen[id] {
			u := ReleaseUsage{ReleaseID: id, Pins: sortedReasons(set)}
			u.Reason = reasonFor(&u, c.policy, c.now())
			out = append(out, u)
		}
	}
	c.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastUsed.Equal(out[j].LastUsed) {
			return out[i].LastUsed.After(out[j].LastUsed)
		}
		return out[i].ReleaseID < out[j].ReleaseID
	})
	return out
}

// Close marks the cache closed, stops background workers and publishes the
// local pin set. Repeated calls return the same final pin save result.
func (c *Cache) Close() error {
	c.mu.Lock()
	c.closed = true
	c.publishRoomLocked()
	c.mu.Unlock()
	if c.evictStop != nil {
		c.evictStopOnce.Do(func() {
			close(c.evictStop)
			c.startEvictWorker()
			<-c.evictDone
		})
	}
	if c.shared != nil {
		var writesErr error
		if c.shared.writes != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			writesErr = c.shared.writes.Close(ctx)
			cancel()
		}
		if c.shared.smb != nil {
			c.shared.smb.Close()
			if c.shared.fallback != nil {
				_ = c.shared.fallback.Close()
			}
		}
		if c.shared.writes != nil {
			return writesErr
		}
	}
	if c.shared == nil {
		c.evictMu.Lock()
		c.drainPendingUnlinks()
		c.evictMu.Unlock()
	}
	// No metadata write outlives Close, including one a provenance record
	// already past its closed check queues afterwards.
	c.closeExperience()
	if c.pinStop == nil {
		return nil
	}
	c.pinOnce.Do(func() {
		close(c.pinStop)
		<-c.pinDone
		c.pinErr = c.writePinsFile()
	})
	return c.pinErr
}

// ---------------------------------------------------------------------------
// internals

func scalePercent(n, pct int64) int64 {
	if n <= 0 {
		return 0
	}
	return (n/100)*pct + ((n%100)*pct)/100
}

func highWatermark(budget int64) int64 { return scalePercent(budget, evictHighPct) }
func lowWatermark(budget int64) int64  { return scalePercent(budget, evictLowPct) }
func hardWatermark(budget int64) int64 { return budget + scalePercent(budget, evictHardPct-100) }

func validKey(releaseID string, segment int) error {
	if releaseID == "" {
		return errors.New("segcache: empty release id")
	}
	if segment < 0 {
		return fmt.Errorf("segcache: negative segment %d", segment)
	}
	return nil
}

func (c *Cache) stripe(releaseID string, segment int) *sync.RWMutex {
	h := maphash.String(c.seed, releaseID) ^ (uint64(segment) * 0x9e3779b97f4a7c15)
	h ^= h >> 29
	return &c.stripes[h%numStripes]
}

func (c *Cache) releaseLocked(releaseID string) *release {
	r := c.rels[releaseID]
	if r == nil {
		r = &release{
			id:   releaseID,
			dir:  filepath.Join(c.dataDir, releaseDirRel(releaseID)),
			segs: make(map[int]*entry),
		}
		c.rels[releaseID] = r
	}
	return r
}

// Reaping forgets the memory index only. Disk provenance remains available
// when the release returns, including records written before any segment.
func (c *Cache) reapReleaseLocked(r *release) {
	if r != nil && r.users == 0 && len(r.segs) == 0 && len(r.deleting) == 0 && !c.pinnedLocked(r.id) {
		delete(c.rels, r.id)
	}
}

func (c *Cache) releaseUse(r *release) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.releaseUseLocked(r)
}

func (c *Cache) releaseUseLocked(r *release) {
	r.users--
	c.reapReleaseLocked(r)
}

// storedExperience is what was last recorded for dir. A record on its way to
// the disk is taken from the queue: a disk can stand still for half a minute,
// and a Play that asks for a film for the first time would wait for the
// records of all the others.
func (c *Cache) storedExperience(dir string) experience {
	c.expMu.Lock()
	body, queued := c.expPending[dir]
	if !queued {
		body, queued = c.expActive[dir]
	}
	c.expMu.Unlock()
	if !queued {
		return readExperience(dir)
	}
	var history experience
	_ = json.Unmarshal(body, &history)
	return history
}

func readExperience(dir string) experience {
	var history experience
	if b, err := os.ReadFile(filepath.Join(dir, "experience.json")); err == nil {
		_ = json.Unmarshal(b, &history)
	}
	return history
}

// loadExperience serializes with writers through metaMu. A previous
// incarnation may still have a provenance write queued when it is reaped.
func (c *Cache) loadExperience(r *release) {
	c.mu.Lock()
	loaded := r.historyLoaded
	c.mu.Unlock()
	if loaded {
		return
	}
	history := c.storedExperience(r.dir)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setExperienceLocked(r, history)
}

func (c *Cache) setExperienceLocked(r *release, history experience) {
	if !r.historyLoaded {
		if ts := r.experience.CachedAt; !ts.IsZero() && (history.CachedAt.IsZero() || ts.Before(history.CachedAt)) {
			history.CachedAt = ts
		}
		r.experience = history
		r.historyLoaded = true
	}
}

func (c *Cache) ensureReleaseDir(r *release, force bool) error {
	r.metaMu.Lock()
	c.loadExperience(r)
	r.metaMu.Unlock()
	r.dirMu.Lock()
	defer r.dirMu.Unlock()
	if !force {
		c.mu.Lock()
		done := r.metaOK
		c.mu.Unlock()
		if done { // another Put wrote it while we waited
			return nil
		}
	}
	if err := writeReleaseMeta(r.dir, r.id); err != nil {
		return fmt.Errorf("create release dir: %w", err)
	}
	c.mu.Lock()
	r.metaOK = true
	c.mu.Unlock()
	return nil
}

func (c *Cache) listOf(e *entry) *lruList {
	if e.parked {
		return &c.parked
	}
	return &c.lru
}

func (c *Cache) insertLocked(r *release, seg int, size, nowNs int64) {
	e := r.segs[seg]
	if e != nil {
		c.used -= e.size
		r.bytes -= e.size
		c.listOf(e).remove(e)
		r.removeEntry(e)
	} else {
		e = &entry{rel: r, seg: seg}
		r.segs[seg] = e
		c.segCount++
	}
	e.size = size
	e.lastUsed = nowNs
	e.touched = nowNs
	e.unverified = false
	e.parked = false
	c.used += size
	r.bytes += size
	r.lastUsed = max(r.lastUsed, nowNs)
	if nowNs > 0 {
		ts := time.Unix(0, nowNs)
		if r.experience.CachedAt.IsZero() || ts.Before(r.experience.CachedAt) {
			r.experience.CachedAt = ts
		}
	}
	c.lru.pushFront(e)
	r.pushEntry(e)
	c.publishRoomLocked()
}

// dropLocked removes e from the resident index. Room still counts its file.
func (c *Cache) dropLocked(e *entry) {
	if e.rel.deleting == nil {
		e.rel.deleting = make(map[int]int)
	}
	e.rel.deleting[e.seg]++
	c.listOf(e).remove(e)
	e.parked = false
	e.rel.removeEntry(e)
	delete(e.rel.segs, e.seg)
	c.used -= e.size
	c.roomUnlinkBytes += e.size
	e.rel.bytes -= e.size
	c.segCount--
	c.publishRoomLocked()
}

func (c *Cache) finishDeletingLocked(r *release, seg int) {
	r.unlinkGeneration++
	if n := r.deleting[seg]; n <= 1 {
		delete(r.deleting, seg)
	} else {
		r.deleting[seg] = n - 1
	}
	c.reapReleaseLocked(r)
}

func (c *Cache) finishDroppedLocked(e *entry, gone bool) {
	c.finishDeletingLocked(e.rel, e.seg)
	if gone {
		c.roomUnlinkBytes -= e.size
	}
	c.publishRoomLocked()
}

func (c *Cache) overBudgetLocked() bool     { return c.budget > 0 && c.used > c.budget }
func (c *Cache) overHardBudgetLocked() bool { return c.budget > 0 && c.used > hardWatermark(c.budget) }

// overLimitLocked reports whether usage is above limit (see limitLocked).
func (c *Cache) overLimitLocked(limit int64) bool { return limit >= 0 && c.used > limit }

// limitLocked is the usage eviction aims for: the budget, or the floor's cap
// when that is lower. -1 means no limit.
func (c *Cache) limitLocked(floorCap int64, floorOK bool) int64 {
	return usageLimit(c.budget, floorCap, floorOK)
}

func usageLimit(budget, floorCap int64, floorOK bool) int64 {
	limit := int64(-1)
	if budget > 0 {
		limit = budget
	}
	if floorOK && (limit < 0 || floorCap < limit) {
		limit = floorCap
	}
	return limit
}

func (c *Cache) pinnedLocked(releaseID string) bool { return len(c.pins[releaseID]) > 0 }

func (c *Cache) initEvictWorker(eager bool) {
	c.evictNote = make(chan struct{}, 1)
	c.evictStop = make(chan struct{})
	c.evictDone = make(chan struct{})
	c.evictWaitCond = sync.NewCond(&c.evictWaitMu)
	if eager {
		c.startEvictWorker()
	}
}

func (c *Cache) startEvictWorker() {
	if c.evictNote == nil {
		return
	}
	c.evictStartOnce.Do(func() {
		select {
		case <-c.evictStop:
			close(c.evictDone)
			return
		default:
		}
		go c.evictLoop()
	})
}

func (c *Cache) signalEvict() {
	if c.evictNote == nil {
		return
	}
	c.startEvictWorker()
	c.evictReq.Add(1)
	select {
	case c.evictNote <- struct{}{}:
	default:
	}
}

// waitEvict blocks until the background eviction worker has completed a pass
// covering all signals sent before waitEvict was called (used by tests).
func (c *Cache) waitEvict() {
	if c.evictNote == nil {
		return
	}
	target := c.evictReq.Load()
	if target == 0 {
		return
	}
	c.startEvictWorker()
	select {
	case c.evictNote <- struct{}{}:
	default:
	}
	c.evictWaitMu.Lock()
	defer c.evictWaitMu.Unlock()
	for c.evictDoneSeq < target {
		select {
		case <-c.evictDone:
			return
		default:
		}
		c.evictWaitCond.Wait()
	}
}

func (c *Cache) evictLoop() {
	defer func() {
		close(c.evictDone)
		c.evictWaitMu.Lock()
		if c.evictWaitCond != nil {
			c.evictWaitCond.Broadcast()
		}
		c.evictWaitMu.Unlock()
	}()
	for {
		select {
		case <-c.evictStop:
			return
		case <-c.evictNote:
		}
		for {
			c.mu.Lock()
			closed := c.closed
			c.mu.Unlock()
			if closed {
				return
			}
			seq := c.evictReq.Load()
			c.evictWorkerPass()
			c.evictWaitMu.Lock()
			c.evictDoneSeq = seq
			if c.evictWaitCond != nil {
				c.evictWaitCond.Broadcast()
			}
			c.evictWaitMu.Unlock()
			if c.evictReq.Load() == seq {
				break
			}
		}
	}
}

func (c *Cache) evictWorkerPass() {
	if c.trimPoolWatermarked(true) {
		return
	}
	if c.shared != nil {
		c.shared.sweepWatermarked()
		return
	}
	c.evictLocal(true)
}

func (c *Cache) shouldWakeEvictLocked(nowNs int64) bool {
	if c.budget > 0 {
		high := highWatermark(c.budget)
		low := lowWatermark(c.budget)
		if c.used >= high && c.used > low && !(c.used <= c.budget && c.segCount <= 1) {
			return true
		}
	}
	if c.floorEnabled && c.files == nil {
		if !c.floorOKSnap || nowNs-c.floorAtNs >= int64(floorStatEvery) {
			return true
		}
		if c.used > c.floorCapSnap {
			return true
		}
	}
	return len(c.pendingUnlinks) > 0
}

func (c *Cache) shouldWakeSharedEvict(used int64) bool {
	nowNs := c.now().UnixNano()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	if c.budget > 0 {
		high := highWatermark(c.budget)
		low := lowWatermark(c.budget)
		if used >= high && used > low {
			return true
		}
	}
	if c.floorEnabled && c.files == nil {
		if !c.floorOKSnap || nowNs-c.floorAtNs >= int64(floorStatEvery) {
			return true
		}
		if used > c.floorCapSnap {
			return true
		}
	}
	return false
}

// dropOverHardBudget cheaply drops the oldest unprotected entries in memory
// when writers push usage past 110% of budget, queuing file unlinks for the
// background worker so Put never unlinks files or waits on evictMu.
func (c *Cache) dropOverHardBudget() {
	prot, gen, ok := c.tryProtected()
	if !ok {
		return
	}
	var pending pendingCacheEvents
	c.mu.Lock()
	if c.closed || !c.overHardBudgetLocked() || c.protGen.Load() != gen {
		c.mu.Unlock()
		return
	}
	if c.protShrank.Swap(false) {
		c.parkDirty = true
	}
	if c.parkDirty {
		c.unparkLocked()
		c.parkDirty = false
	}
	target := c.budget
	var evictedBytes int64
	evictedEntries := 0
	rank := c.policy.ranking(c.now())
	for c.used > target {
		e, _ := c.victimLocked(prot, rank)
		if e == nil {
			break
		}
		if c.pinnedLocked(e.rel.id) || prot[e.rel.id] {
			c.lru.remove(e)
			e.parked = true
			c.parked.pushFront(e)
			continue
		}
		c.metrics.EvictedBytes += e.size
		evictedBytes += e.size
		evictedEntries++
		c.dropLocked(e)
		c.pendingUnlinks = append(c.pendingUnlinks, e)
		c.pendingUnlinkBytes += e.size
	}
	c.recordEvictionLocked(evictedBytes, evictedEntries, &pending)
	c.checkBudgetTransitionLocked(&pending)
	c.mu.Unlock()
	c.publishPendingEvents(pending)
}

// drainPendingUnlinks unlinks any entries previously dropped in Put. Callers
// hold evictMu so floor measurements see consistent disk space.
func (c *Cache) drainPendingUnlinks() {
	for {
		c.mu.Lock()
		if len(c.pendingUnlinks) == 0 {
			c.mu.Unlock()
			return
		}
		batch := c.pendingUnlinks
		c.pendingUnlinks = nil
		c.mu.Unlock()
		if err := c.deleteFiles(batch, true); err != nil {
			c.logger.Warn("evict segments", "err", err)
		}
	}
}

func (c *Cache) evictThresholdsLocked(floorCap int64, floorOK bool, watermarked bool) (trigger bool, target, limit int64) {
	limit = c.limitLocked(floorCap, floorOK)
	if limit < 0 {
		return false, -1, -1
	}
	if !watermarked {
		return c.used > limit, limit, limit
	}
	target = limit
	if c.budget > 0 {
		high := highWatermark(c.budget)
		low := lowWatermark(c.budget)
		if low < target {
			target = low
		}
		if c.used >= high && !(c.used <= limit && c.segCount <= 1) {
			trigger = true
		}
	}
	if floorOK && c.used > floorCap {
		trigger = true
	}
	if c.used <= target {
		return false, target, limit
	}
	return trigger, target, limit
}

// evict brings usage down to the limit synchronously (for SetBudget, Unpin,
// Protect, SetDiskUsage, Sweep and indexDisk), skipping pinned and protected
// releases.
func (c *Cache) evict() {
	if c.trimPool() {
		return
	}
	if c.shared != nil {
		if c.shared.smb != nil && c.shared.localFallback() == nil {
			c.shared.log(c.shared.trimDiskSpace(false, false))
		}
		c.shared.sweep(false)
		return
	}
	c.evictLocal(false)
}

// evictLocal runs one eviction pass under evictMu. When watermarked is true
// (background worker), budget eviction starts at 95% and evicts down to 90%.
func (c *Cache) evictLocal(watermarked bool) {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()
	c.evictLocalTarget(watermarked, false, -1, time.Time{})
}

// evictLocalTarget requires evictMu.
func (c *Cache) evictLocalTarget(watermarked, forceFloor bool, need int64, cutoff time.Time) (int64, error) {
	c.drainPendingUnlinks()
	var floorCap int64
	var floorOK bool
	if need < 0 {
		floorCap, floorOK = c.floorCap(c.localUsed, forceFloor)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, nil
	}
	trigger, _, _ := c.evictThresholdsLocked(floorCap, floorOK, watermarked)
	if !trigger && need < 0 {
		c.mu.Unlock()
		return 0, nil
	}
	c.mu.Unlock()

	prot, shrank := c.protected() // user callback; never under c.mu

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, nil
	}
	if shrank || c.protShrank.Swap(false) {
		c.parkDirty = true
	}
	if c.parkDirty {
		c.unparkLocked()
		c.parkDirty = false
	}
	trigger, target, limit := c.evictThresholdsLocked(floorCap, floorOK, watermarked)
	if need >= 0 {
		trigger = true
		target = max(c.used-need, 0)
	}
	var victims []*entry
	var evictedBytes int64
	if trigger {
		rank := c.policy.ranking(c.now())
		for c.used > target && !(watermarked && limit >= 0 && c.used <= limit && c.segCount <= 1) {
			e, score := c.victimLocked(prot, rank)
			if e == nil {
				break
			}
			if c.pinnedLocked(e.rel.id) || prot[e.rel.id] {
				c.lru.remove(e)
				e.parked = true
				c.parked.pushFront(e)
				continue
			}
			if !cutoff.IsZero() && score > cutoff.UnixNano() {
				break
			}
			c.metrics.EvictedBytes += e.size
			evictedBytes += e.size
			c.dropLocked(e)
			victims = append(victims, e)
		}
	}
	var pending pendingCacheEvents
	c.recordEvictionLocked(evictedBytes, len(victims), &pending)
	c.checkBudgetTransitionLocked(&pending)
	if c.overLimitLocked(limit) {
		if now := c.now(); now.Sub(c.lastOverLog) >= overBudgetLogEvery {
			c.lastOverLog = now
			if c.overBudgetLocked() {
				c.logger.Warn("segment cache over budget: everything left is pinned or protected",
					"used", c.used, "budget", c.budget, "segments", c.segCount)
			} else {
				c.logger.Warn("segment cache volume below its free-space floor: everything left is pinned or protected",
					"used", c.used, "shortBytes", c.used-limit, "segments", c.segCount)
			}
		}
	}
	hook := c.beforeUnlink
	c.mu.Unlock()
	c.publishPendingEvents(pending)

	if hook != nil && len(victims) > 0 {
		hook()
	}
	err := c.deleteFiles(victims, false)
	if err != nil {
		c.logger.Warn("evict segments", "err", err)
	}
	c.drainPendingUnlinks()
	return evictedBytes, err
}

// unparkLocked merges the parked list back into the LRU list, ordered by
// lastUsed (both lists are already roughly in that order).
func (c *Cache) unparkLocked() {
	if c.parked.n == 0 {
		return
	}
	var merged lruList
	for c.lru.head != nil || c.parked.head != nil {
		a, b := c.lru.head, c.parked.head
		var pick *entry
		if b == nil || (a != nil && a.lastUsed >= b.lastUsed) {
			pick = a
			c.lru.remove(a)
		} else {
			pick = b
			c.parked.remove(b)
		}
		pick.parked = false
		merged.pushBack(pick)
	}
	c.lru = merged
}

// deleteFiles unlinks the files of entries already dropped from the index,
// unless a concurrent Put re-added the key meanwhile (then the file on disk
// is the new version and must stay).
func (c *Cache) deleteFiles(victims []*entry, fromPending bool) error {
	var errs []error
	for _, e := range victims {
		st := c.stripe(e.rel.id, e.seg)
		st.Lock()
		c.mu.Lock()
		_, readded := e.rel.segs[e.seg]
		c.mu.Unlock()
		gone := readded
		if !readded {
			path := filepath.Join(e.rel.dir, segName(e.seg))
			err := os.Remove(path)
			gone = err == nil || errors.Is(err, fs.ErrNotExist)
			if !gone {
				errs = append(errs, err)
			}
		}
		c.mu.Lock()
		if fromPending {
			c.pendingUnlinkBytes -= e.size
		}
		c.finishDroppedLocked(e, gone)
		c.mu.Unlock()
		st.Unlock()
	}
	return errors.Join(errs...)
}

// protected returns the current protected set (cached for protectTTL) and
// whether it shrank compared to the previous one.
func (c *Cache) protected() (map[string]bool, bool) {
	c.protMu.Lock()
	defer c.protMu.Unlock()
	return c.protectedLocked(false)
}

func (c *Cache) refreshProtection() map[string]bool {
	c.protMu.Lock()
	defer c.protMu.Unlock()
	set, _ := c.protectedLocked(true)
	return set
}

func (c *Cache) protectedLocked(refresh bool) (map[string]bool, bool) {
	if c.protFn == nil {
		return nil, false
	}
	gen := c.protGen.Load()
	now := c.now()
	if !refresh && c.protValid && now.Sub(c.protAt) < c.protectTTL && !now.Before(c.protAt) {
		return c.protSet, false
	}
	raw := c.protFn()
	set := make(map[string]bool, len(raw))
	for id, ok := range raw {
		if ok {
			set[id] = true
		}
	}
	shrank := false
	if c.protValid {
		for id := range c.protSet {
			if !set[id] {
				shrank = true
				break
			}
		}
	}
	if shrank {
		c.protShrank.Store(true)
	}
	c.protSet, c.protAt, c.protValid = set, now, true
	c.protSnap.Store(&protSnapshot{set: set, at: now, gen: gen})
	return set, shrank
}

// tryProtected returns the protected set without blocking if another goroutine
// is currently inside the protection callback.
func (c *Cache) tryProtected() (set map[string]bool, gen uint64, ok bool) {
	if !c.hasProtFn.Load() {
		return nil, c.protGen.Load(), true
	}
	gen = c.protGen.Load()
	now := c.now()
	if snap := c.protSnap.Load(); snap != nil && snap.gen == gen && now.Sub(snap.at) < c.protectTTL && !now.Before(snap.at) {
		return snap.set, gen, true
	}
	if !c.protMu.TryLock() {
		return nil, 0, false
	}
	defer c.protMu.Unlock()
	set, _ = c.protectedLocked(false)
	return set, c.protGen.Load(), true
}

func sortedReasons(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	slices.Sort(out)
	return out
}

func (c *Cache) pinsSnapshotLocked() map[string][]string {
	out := make(map[string][]string, len(c.pins))
	for id, set := range c.pins {
		if len(set) > 0 {
			out[id] = sortedReasons(set)
		}
	}
	return out
}

func (c *Cache) notePins() {
	if c.pinNote == nil {
		c.savePinsWithWarning()
		return
	}
	select {
	case c.pinNote <- struct{}{}:
	default:
	}
}

func (c *Cache) writePinsLoop() {
	defer close(c.pinDone)
	for {
		select {
		case <-c.pinStop:
			return
		case <-c.pinNote:
			c.savePinsWithWarning()
		}
	}
}

func (c *Cache) savePinsWithWarning() {
	err := c.writePinsFile()
	if err == nil {
		return
	}
	now := c.now()
	c.pinLogMu.Lock()
	log := c.lastPinLog.IsZero() || now.Before(c.lastPinLog) || now.Sub(c.lastPinLog) >= time.Minute
	if log {
		c.lastPinLog = now
	}
	c.pinLogMu.Unlock()
	if log {
		c.logger.Warn("save segment cache pins", "err", err)
	}
}

func (c *Cache) writePinsFile() error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	c.mu.Lock()
	snap := c.pinsSnapshotLocked() // taken under saveMu so the last writer wins with the newest state
	c.mu.Unlock()
	b, err := json.MarshalIndent(pinsFile{Version: 1, Pins: snap}, "", "  ")
	if err != nil {
		return fmt.Errorf("segcache: encode pins: %w", err)
	}
	// Rename publishes the new pin set. Fsyncing this small manifest on every
	// play and stop dominated time-to-first-byte; a crash may observe the
	// previous set, and the next playback re-pins from the live session.
	if err := writeFileAtomic(filepath.Join(c.dir, pinsFileName), b); err != nil {
		return fmt.Errorf("segcache: save pins: %w", err)
	}
	return nil
}

// loadPins reads pins.json. A
// corrupt pins file is logged and ignored (the cache stays usable).
func (c *Cache) loadPins() error {
	path := filepath.Join(c.dir, pinsFileName)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("segcache: read pins: %w", err)
	}
	var pf pinsFile
	if err := json.Unmarshal(b, &pf); err != nil {
		c.logger.Warn("ignoring corrupt pins file", "path", path, "err", err)
		return nil
	}
	for id, reasons := range pf.Pins {
		for _, r := range reasons {
			if id == "" || r == "" {
				continue
			}
			if c.pins[id] == nil {
				c.pins[id] = make(map[string]struct{})
			}
			c.pins[id][r] = struct{}{}
		}
	}
	return nil
}

// discoverLocked checks only the requested key. The caller holds a stripe
// lock and mu. Drop mu during disk I/O so other keys can continue.
func (c *Cache) discoverLocked(ctx context.Context, id string, seg int) *release {
	if c.passThrough || c.closed || ctx.Err() != nil || validKey(id, seg) != nil {
		return nil
	}
	r := c.releaseLocked(id)
	if r.segs[seg] != nil || r.deleting[seg] > 0 {
		return r
	}
	r.users++
	defer c.releaseUseLocked(r)
	loadHistory := !r.historyLoaded
	generation := r.unlinkGeneration
	c.mu.Unlock()
	dir := filepath.Join(c.dataDir, releaseDirRel(id))
	path := filepath.Join(dir, segName(seg))
	info, corrupt := inspectSegment(ctx, id, dir, path)
	var history experience
	if info != nil && loadHistory && ctx.Err() == nil {
		history = c.storedExperience(dir)
	}
	c.mu.Lock()
	if c.closed || ctx.Err() != nil {
		return nil
	}
	if r.segs[seg] != nil || r.deleting[seg] > 0 || r.unlinkGeneration != generation {
		return r
	}
	if corrupt {
		// Fence a concurrent discovery or startup stat across the unlink.
		if r.deleting == nil {
			r.deleting = make(map[int]int)
		}
		r.deleting[seg]++
		c.mu.Unlock()
		_ = os.Remove(path)
		c.mu.Lock()
		c.finishDeletingLocked(r, seg)
		return r
	}
	if info == nil {
		return r
	}
	if loadHistory {
		c.setExperienceLocked(r, history)
	}
	r.metaOK = true
	c.insertLocked(r, seg, info.Size()-headerSize, info.ModTime().UnixNano())
	return r
}

func inspectSegment(ctx context.Context, id, dir, path string) (fs.FileInfo, bool) {
	info, err := os.Stat(path)
	if err != nil || ctx.Err() != nil {
		return nil, false
	}
	stored, err := readReleaseMeta(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errCorrupt) {
		return nil, false
	}
	if stored != id || info.Size() < headerSize {
		return nil, true
	}
	if ctx.Err() != nil {
		return nil, false
	}
	if _, err := peekSegment(path, info.Size()-headerSize, 0); err != nil {
		return nil, errors.Is(err, errCorrupt)
	}
	return info, false
}

// indexDisk accounts for existing local segments once. Run starts it after
// listening. Cached reads continue to discover data on demand.
func (c *Cache) indexDisk(ctx context.Context) error {
	if c.indexed.Load() {
		return nil
	}
	c.indexMu.Lock()
	defer c.indexMu.Unlock()
	if c.indexed.Load() {
		return nil
	}
	info, err := os.Lstat(c.dataDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// The configured cache root may also contain unrelated files. Follow
	// only the layout written by releaseDirRel, without following a data symlink.
	if info != nil && !info.IsDir() {
		return nil
	}
	// Without the data folder itself the count is tried again later. A folder in
	// it that can't be read is left out: the rest counts, or the count would
	// never end.
	var scanErr error
	unread := func(dir string, depth int, err error) {
		if depth == 0 {
			scanErr = err
			return
		}
		c.logger.Warn("cache folder left out of the count because it can't be read", "folder", dir, "err", err)
	}
	var walk func(string, int)
	walk = func(dir string, depth int) {
		f, err := os.Open(dir)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				unread(dir, depth, err)
			}
			return
		}
		defer f.Close()
		var id string
		var history experience
		if depth == 2 {
			stored, err := readReleaseMeta(dir)
			if err != nil || filepath.Join(c.dataDir, releaseDirRel(stored)) != dir {
				return
			}
			id = stored
			if b, err := os.ReadFile(filepath.Join(dir, "experience.json")); err == nil {
				_ = json.Unmarshal(b, &history)
			}
		}
		for {
			entries, err := f.ReadDir(32)
			for _, de := range entries {
				if ctx.Err() != nil {
					return
				}
				path := filepath.Join(dir, de.Name())
				if id != "" && strings.HasSuffix(de.Name(), tmpExt) && !de.IsDir() {
					if info, err := de.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
						_ = os.Remove(path)
					}
					continue
				}
				if depth < 2 && de.IsDir() {
					name := de.Name()
					shard := depth == 0 && len(name) == 2 && strings.Trim(name, "0123456789abcdef") == ""
					release := depth == 1 && validFile(name) && strings.HasPrefix(name, filepath.Base(dir))
					if shard || release {
						walk(path, depth+1)
					}
					continue
				}
				if id == "" || !de.Type().IsRegular() {
					continue
				}
				if seg, ok := parseSegName(de.Name()); ok {
					c.accountSegment(ctx, id, seg, path, history)
				}
			}
			if ctx.Err() != nil {
				return
			}
			c.mu.Lock()
			pooled := c.files != nil
			c.mu.Unlock()
			if !pooled {
				c.evictLocal(false)
			}
			if err != nil {
				if err != io.EOF {
					unread(dir, depth, err)
				}
				return
			}
		}
	}
	walk(c.dataDir, 0)
	if err := ctx.Err(); err != nil {
		return err
	}
	if scanErr != nil {
		return scanErr
	}
	c.mu.Lock()
	if c.files != nil && c.segCount > 1 {
		c.restoreRecencyLocked()
	}
	c.indexed.Store(true)
	c.publishRoomLocked()
	c.mu.Unlock()
	return nil
}

// accountSegment uses file metadata for the startup byte count. Get and
// Peek still validate the contents before serving them.
func (c *Cache) accountSegment(ctx context.Context, id string, seg int, path string, history experience) {
	for ctx.Err() == nil {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}
		r := c.releaseLocked(id)
		if r.segs[seg] != nil || r.deleting[seg] > 0 {
			c.mu.Unlock()
			return
		}
		r.users++
		generation := r.unlinkGeneration
		c.mu.Unlock()

		// Keep disk IO outside both the cache and stripe locks. A writer
		// publishing this key wins, and a completed unlink invalidates the stat.
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() < headerSize {
			c.releaseUse(r)
			return
		}
		st := c.stripe(id, seg)
		st.RLock()
		c.mu.Lock()
		retry := false
		switch {
		case c.closed:
		case r.segs[seg] != nil || r.deleting[seg] > 0:
		case r.unlinkGeneration != generation:
			retry = true
		default:
			c.setExperienceLocked(r, history)
			c.insertAccountedLocked(r, seg, info)
		}
		c.releaseUseLocked(r)
		c.mu.Unlock()
		st.RUnlock()
		if !retry {
			return
		}
	}
}

func (c *Cache) insertAccountedLocked(r *release, seg int, info fs.FileInfo) {
	r.metaOK = true
	c.insertLocked(r, seg, info.Size()-headerSize, info.ModTime().UnixNano())
	r.segs[seg].unverified = true
}

// Directory enumeration order need not reflect the last read of a segment.
// Restore both LRU indexes before comparing cached files across a restart.
func (c *Cache) restoreRecencyLocked() {
	entries := make([]*entry, 0, c.segCount)
	for _, r := range c.rels {
		for _, e := range r.segs {
			entries = append(entries, e)
		}
		r.head, r.tail = nil, nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].lastUsed < entries[j].lastUsed })
	c.lru, c.parked = lruList{}, lruList{}
	for _, e := range entries {
		c.listOf(e).pushFront(e)
		e.rel.pushEntry(e)
	}
}

// SetBlockCheck prevents background writers from refilling owner-blocked releases.
func (c *Cache) SetBlockCheck(check func(string) bool) {
	c.ownerMu.Lock()
	defer c.ownerMu.Unlock()
	c.blockCheck = check
}

// ClearUnpinned refuses protected data on both backends and waits for local
// writers before removing bytes. Shared pins are also checked transactionally.
func (c *Cache) ClearUnpinned(id string) error {
	return c.clearUnpinned(id, nil, false)
}

// ClearBlockedRelease drops owner and resume retention for an explicitly
// blocked release. Live readers and other protections still hold it.
func (c *Cache) ClearBlockedRelease(id string) error {
	return c.clearUnpinned(id, []string{"owner", "playback:inprogress"}, true)
}

// ClearWithPinOverrides discards only the requested retention pins while
// holding the same guard used to check playback pins and retire bytes.
func (c *Cache) ClearWithPinOverrides(id string, reasons ...string) error {
	return c.clearUnpinned(id, reasons, false)
}

func (c *Cache) clearUnpinned(id string, discard []string, blocked bool) error {
	if err := validKey(id, 0); err != nil {
		return err
	}
	c.ownerMu.Lock()
	defer c.ownerMu.Unlock()
	if len(discard) > 0 && c.refreshProtection()[id] {
		return errors.New("release still in use")
	}
	for _, reason := range discard {
		if err := c.unpin(id, reason, false); err != nil {
			return err
		}
	}
	pinned, err := c.releasePinned(id)
	if err != nil {
		return err
	}
	if pinned {
		return errors.New("release still pinned")
	}
	if len(discard) == 0 && c.refreshProtection()[id] {
		return errors.New("release still in use")
	}
	if c.shared != nil && blocked {
		return c.shared.removeBlocked(id)
	}
	if err := c.Remove(id); err != nil {
		return err
	}
	if c.ReleaseBytes(id) != 0 {
		return errors.New("cached bytes remain")
	}
	return nil
}

func (c *Cache) releasePinned(id string) (bool, error) {
	if c.shared != nil {
		if c.shared.writes != nil {
			c.shared.pinMu.Lock()
			active := len(c.shared.active[id]) != 0
			c.shared.pinMu.Unlock()
			if active {
				return true, nil
			}
		}
		ctx, cancel := c.shared.context()
		defer cancel()
		var pinned bool
		err := c.shared.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM segcache_pins
			WHERE release_id=? AND (expires=0 OR expires>`+c.shared.nowSQL()+`))`, id).Scan(&pinned)
		return pinned, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pins[id]) > 0, nil
}
