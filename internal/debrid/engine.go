package debrid

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/diskroom"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/ramcache"
	"github.com/braedonsaunders/ether/internal/retryafter"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// Streaming parameters. The segment cache stores fixed blocks; HTTP range
// requests span runs of blocks whose length grows from one block (fast
// first byte) towards ChunkBytes.
const (
	maxIdleFiles        = 32
	defaultBlockSize    = 512 << 10 // cache unit and first-request size
	defaultMaxRunBytes  = 8 << 20   // config.Debrid.ChunkBytes default
	awaitedTextRuns     = 4         // of the longest run, for text that a viewer waits for: 32 MiB
	awaitedTextMemory   = 12        // blocks of such a run in memory, without a disk cache (6 MiB); two readers share them, and may ask again
	freshRunBlocks      = 8         // first request at a new position: 4 MiB of 512 KiB blocks
	defaultConnections  = 4         // config.Debrid.MaxConnections default
	minReadAheadBytes   = 8 << 20
	maxReadAheadBytes   = 32 << 20
	readAheadSeconds    = 10 // adaptive window: seconds of measured reader consumption
	memBlocksPerFile    = 24 // in-memory blocks per open file (12 MiB)
	recentStoredBlocks  = 64 // write markers when the disk cache tracks presence itself
	defaultHedgeDelay   = 400 * time.Millisecond
	idleFileTTL         = 15 * time.Minute
	pinnedHeadBytes     = 4 << 20
	pinnedTailBytes     = 32 << 20         // includes large Android MKV Cues windows (#326)
	sideReadTailBytes   = 4 << 20          // EOF container-index window for non-DirectPlay side-reads
	tailPrefetchBytes   = 2 << 20          // container index (MKV Cues / MP4 moov) at the end
	tailPrefetchTimeout = 10 * time.Second // bounds one background tail prefetch
	maxRangeAttempts    = 4
	maxLinkFailures     = 3
	expiryRelinkWindow  = 5 * time.Minute
	torBoxRenewalDelay  = 2 * time.Second
	torBoxRenewalHold   = 15 * time.Second
	readAtDefaultBudget = 2 * time.Minute
	// bodyStallTimeout bounds a media read that receives no bytes at all.
	// The transport only times out headers; a CDN connection that stays
	// open but stops sending would otherwise hold a block's flight (and
	// every reader waiting on it) for the file's lifetime.
	bodyStallTimeout = 15 * time.Second
	// Opportunistic warming and subtitle extraction must yield promptly to playback.
	warmDemandWait = time.Second
	// pluginFirstByteWait bounds the wait for the FIRST body byte of a
	// demand read on a plugin direct stream (Payload.PluginStream). An
	// Easynews region nobody has read recently needs 30-150 s before its
	// first byte (measured), far past bodyStallTimeout; cancelling and
	// re-asking does not shorten it, so the demand read holds one
	// connection. Later bytes keep bodyStallTimeout.
	pluginFirstByteWait = 180 * time.Second
)

// errRunCancelled marks blocks whose read-ahead run was cancelled by a
// seek; a reader waiting on one simply fetches it again.
var errRunCancelled = errors.New("debrid: read-ahead cancelled")

// errBodyStalled is a media response that delivered no bytes for
// bodyStallTimeout; the read is retried from the block it stopped in.
var errBodyStalled = errors.New("debrid: media response stalled")

// errFirstByteStalled is a plugin stream's demand read that got no body
// byte within pluginFirstByteWait. The wait was the retry budget, so the
// range fails instead of asking again. It is also an errBodyStalled.
var errFirstByteStalled = fmt.Errorf("%w before the first byte", errBodyStalled)

// EngineOptions configure an Engine.
type EngineOptions struct {
	// Inner serves every non-debrid payload (the Usenet stream engine).
	Inner core.Engine
	// Health checks non-debrid payloads; nil when Inner does not implement
	// core.HealthChecker.
	Health core.HealthChecker
	// Cache stores fetched blocks on disk (nil keeps them in memory only).
	Cache       core.SegmentCache
	MemoryCache *ramcache.Cache
	// DiskRoom bounds what waits for the cache disk. nil is a room of its own.
	DiskRoom *diskroom.Room
	// HTTPClient and HedgeClient read media; they must use separate
	// connection pools so a hedged request opens a fresh connection.
	HTTPClient  *http.Client
	HedgeClient *http.Client
	// WrapMediaTransport wraps each engine-owned media transport while retaining
	// its shared connection cap. Ignored for explicitly supplied clients.
	WrapMediaTransport func(http.RoundTripper) http.RoundTripper
	Logger             *slog.Logger
	Now                func() time.Time
	HedgeDelay         time.Duration // 0 = 400ms; negative disables hedging
	BlockSize          int64         // tests; 0 = 512 KiB
}

// Engine implements core.Engine and core.HealthChecker: debrid payloads
// are served from HTTPS range requests; anything else goes to Inner.
type Engine struct {
	svc                      *Service
	inner                    core.Engine
	inHC                     core.HealthChecker
	cache                    core.SegmentCache
	memoryCache              *ramcache.Cache
	diskRoom                 *diskroom.Room
	hc                       *http.Client
	hedge                    *http.Client
	ownedPrimary, ownedHedge bool
	rangeTraffic             [fetchSpeedProbe + 1]mediaRangeTraffic
	log                      *slog.Logger
	now                      func() time.Time
	delay                    time.Duration
	block                    int64
	stall                    time.Duration // bodyStallTimeout; tests shorten it

	memoryFiles atomic.Int64 // remote files with at least one open reference
	historyMu   sync.Mutex
	history     *lru.Cache[historyKey, []byte] // pass-through only

	// limit caps connections per media host across both owned transports;
	// backoff spaces requests to a host whose connections keep failing.
	limit           *connCap
	gate            *hostGate
	mediaGate       *hostGate
	directRanges    atomic.Int32 // open direct responses using the shared media budget
	backgroundRange chan struct{}
	backgroundNext  time.Time // guarded by backgroundRange
	backoff         *hostBackoff

	// hcReplay and hedgeReplay refuse redirects: media reads whose link
	// rides a remembered edge run through them, so a signed URL (and its
	// token, as Go's Referer) never hops to an unvetted host.
	hcReplay, hedgeReplay *http.Client

	// recent records edges that served completed media blocks, per provider
	// account, so a file whose provider-pinned edge died can replay its
	// link on another edge of the same account (see reroute).
	recent recentEdges
	spans  hostSpans

	ctx    context.Context
	cancel context.CancelFunc

	mu                    sync.Mutex
	closed                bool
	wg                    sync.WaitGroup
	diskWrites            sync.WaitGroup // begun only while the engine isn't closed (beginWrite)
	memoryDone            chan struct{}  // lifetime of the cache trim loop
	files                 map[string]*remoteFile
	reading               map[*remoteFile]struct{} // refs > 0, replaced files included
	openFiles             map[string]int
	clearingDisk          map[string]chan struct{}
	providerMedia         *providerMediaBudget
	torBoxMedia           torBoxMediaBudget
	mediaPauseMu          sync.Mutex
	mediaPauses           map[string]mediaPause
	backgroundMediaPauses map[string]mediaPause
	speedChecks           sync.Map // per-file connection channel -> context.CancelFunc

	stats engineCounters

	// Streaming leases (cluster.go), clustered only.
	leaseOnce sync.Once
	leaseKick chan struct{}
	leaseDone chan struct{}
}

type engineCounters struct {
	memHits, diskHits, fetched, bytes, hedges, hedgeWins, refreshes, errors atomic.Int64
	// providerBytes is bytes fetched per debrid account (config ID →
	// *atomic.Int64), so Statistics can show what each account served.
	providerBytes sync.Map
}

func (c *engineCounters) addProviderBytes(provider string, n int64) {
	if provider == "" || n <= 0 {
		return
	}
	v, ok := c.providerBytes.Load(provider)
	if !ok {
		v, _ = c.providerBytes.LoadOrStore(provider, new(atomic.Int64))
	}
	v.(*atomic.Int64).Add(n)
}

// EngineStats is the engine part of the debrid admin status.
type EngineStats struct {
	OpenFiles     int   `json:"openFiles"`
	BlockBytes    int64 `json:"blockBytes"`
	MemoryHits    int64 `json:"memoryHits"`
	DiskHits      int64 `json:"diskHits"`
	BlocksFetched int64 `json:"blocksFetched"`
	BytesFetched  int64 `json:"bytesFetched"`
	Hedges        int64 `json:"hedges"`
	HedgeWins     int64 `json:"hedgeWins"`
	LinkRefreshes int64 `json:"linkRefreshes"`
	Errors        int64 `json:"errors"`
	// ProviderBytes is bytes fetched since start per debrid account ID.
	ProviderBytes map[string]int64 `json:"providerBytes,omitempty"`
}

var (
	_ core.Engine               = (*Engine)(nil)
	_ core.HealthChecker        = (*Engine)(nil)
	_ core.ReleaseHealthChecker = (*Engine)(nil)
)

// Busy debrid CDN edges can take several seconds to accept a connection and
// finish the TLS handshake (5.08s was observed). Failing at 5s threw away
// a handshake about to complete and started another, which is slower again
// on the same node. The generous connect and TLS limits only cover setting
// up the connection; ResponseHeaderTimeout still bounds a server that
// accepts and then never answers, and bodyStallTimeout a stalled body.
const (
	mediaDialTimeout = 10 * time.Second
	mediaTLSTimeout  = 15 * time.Second
)

func newStreamingTransport(limit *connCap) *http.Transport {
	tr := newDebridClient(0).Transport.(*http.Transport)
	configureStreamingTransport(tr, limit)
	return tr
}

func configureStreamingTransport(tr *http.Transport, limit *connCap, wrap ...func(dialFunc) dialFunc) {
	dial := egress.TCPDialer(mediaDialTimeout, 30*time.Second)
	for _, apply := range wrap {
		dial = apply(dial)
	}
	if limit != nil {
		// Do not start a speculative extra dial in a full transport.
		// It would ask both pools to drop idle connections just as
		// the completed responses return theirs. The shared cap still
		// covers the two transports together and host cooldowns.
		tr.MaxConnsPerHost = limit.limit
		dial = limit.wrap(dial)
	}
	tr.DialContext = dial
	tr.ForceAttemptHTTP2 = true
	tr.MaxIdleConns = 64
	tr.MaxIdleConnsPerHost = 16
	tr.IdleConnTimeout = 120 * time.Second
	tr.TLSHandshakeTimeout = mediaTLSTimeout
	tr.ResponseHeaderTimeout = 15 * time.Second
	tr.ExpectContinueTimeout = time.Second
	tr.ReadBufferSize = 64 << 10
	tr.WriteBufferSize = 16 << 10
}

// NewEngine wraps inner with debrid streaming.
func NewEngine(svc *Service, opts EngineOptions) *Engine {
	e := &Engine{svc: svc, inner: opts.Inner, inHC: opts.Health, cache: opts.Cache, memoryCache: opts.MemoryCache, diskRoom: opts.DiskRoom, hc: opts.HTTPClient, hedge: opts.HedgeClient,
		log: opts.Logger, now: opts.Now, delay: opts.HedgeDelay, block: opts.BlockSize, stall: bodyStallTimeout, files: map[string]*remoteFile{}, openFiles: map[string]int{}, clearingDisk: map[string]chan struct{}{}}
	if e.inHC == nil {
		e.inHC, _ = opts.Inner.(core.HealthChecker)
	}
	// The primary and hedge pools share one per-host connection cap: the
	// CDN counts every open connection from this server.
	e.providerMedia = newProviderMediaBudget()
	e.torBoxMedia.log = e.log
	e.backgroundRange = make(chan struct{}, 1)
	limit := newConnCap(defaultHostConnections)
	limit.dialGap = 250 * time.Millisecond
	var owned []*http.Client
	client := func() *http.Client {
		base := newDebridClient(0)
		t := base.Transport.(*http.Transport)
		configureStreamingTransport(t, limit, e.wrapProviderDial)
		guard := &safefetch.Guard{Dial: t.DialContext, RequireProxyDNSOrigin: true}
		guarded := guard.Client(base)
		guarded.Transport = capTransport{guarded.Transport, limit}
		owned = append(owned, guarded)
		if opts.WrapMediaTransport != nil {
			wrapped := *guarded
			wrapped.Transport = opts.WrapMediaTransport(guarded.Transport)
			return &wrapped
		}
		return guarded
	}
	if e.hc == nil {
		e.hc = client()
		e.ownedPrimary = opts.WrapMediaTransport == nil
	}
	if e.hedge == nil {
		e.hedge = client()
		e.ownedHedge = opts.WrapMediaTransport == nil
	}
	e.hcReplay = noRedirect(e.hc)
	e.hedgeReplay = noRedirect(e.hedge)
	limit.closeIdle = func() {
		for _, t := range owned {
			t.CloseIdleConnections()
		}
	}
	if e.log == nil {
		e.log = slog.Default()
	}
	if e.diskRoom == nil {
		e.diskRoom = diskroom.New(e.log)
	}
	limit.log = e.log
	e.limit = limit
	e.gate = newHostGate(limit)
	e.gate.log = e.log
	if svc != nil {
		e.mediaGate = newHostGate(limit)
		e.mediaGate.limit = func(string) (int, time.Time) {
			_, configured, _ := e.tuning()
			return configured, time.Time{}
		}
	}
	e.backoff = newHostBackoff(e.log)
	if e.now == nil {
		e.now = time.Now
	}
	if e.delay == 0 {
		e.delay = defaultHedgeDelay
	}
	if _, configurable := e.cache.(passThroughCache); configurable || e.cache == nil {
		e.history = lru.New(lru.Options[historyKey, []byte]{
			MaxCost: historyBytesTotal,
			Cost:    func(_ historyKey, data []byte) int64 { return int64(cap(data)) },
		})
	}
	if e.block <= 0 {
		e.block = defaultBlockSize
	}
	if svc != nil {
		svc.setMediaPauseHooks(e)
	}
	e.ctx, e.cancel = context.WithCancel(context.Background())
	e.memoryDone = make(chan struct{})
	go e.watchMemory()
	return e
}

// Inner returns the wrapped engine.
func (e *Engine) Inner() core.Engine { return e.inner }

// Close cancels in-flight fetches and drops this node's streaming leases.
// The inner engine is closed by its owner.
func (e *Engine) Close() error {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	e.cancel()
	e.leaseOnce.Do(func() {}) // no worker may start after Close
	e.wg.Wait()
	e.diskWrites.Wait()
	if e.memoryDone != nil {
		<-e.memoryDone
	}
	if e.leaseDone != nil {
		select {
		case <-e.leaseDone:
		case <-time.After(10 * time.Second):
		}
	}
	return nil
}

// Stats reports engine counters.
func (e *Engine) Stats() EngineStats {
	e.mu.Lock()
	open := 0
	for _, f := range e.files {
		if f.refs > 0 {
			open++
		}
	}
	e.mu.Unlock()
	var byProvider map[string]int64
	e.stats.providerBytes.Range(func(k, v any) bool {
		if byProvider == nil {
			byProvider = map[string]int64{}
		}
		byProvider[k.(string)] = v.(*atomic.Int64).Load()
		return true
	})
	return EngineStats{OpenFiles: open, BlockBytes: e.block, MemoryHits: e.stats.memHits.Load(), DiskHits: e.stats.diskHits.Load(),
		BlocksFetched: e.stats.fetched.Load(), BytesFetched: e.stats.bytes.Load(), Hedges: e.stats.hedges.Load(),
		HedgeWins: e.stats.hedgeWins.Load(), LinkRefreshes: e.stats.refreshes.Load(), Errors: e.stats.errors.Load(),
		ProviderBytes: byProvider}
}

// tuning reads the live config knobs.
func (e *Engine) tuning() (maxRunBlocks int64, conns int, fixedAhead int64) {
	cfg := e.svc.Config()
	run := cfg.ChunkBytes
	if run <= 0 {
		run = defaultMaxRunBytes
	}
	maxRunBlocks = max(1, run/e.block)
	conns = cfg.MaxConnections
	if conns <= 0 {
		conns = defaultConnections
	}
	switch {
	case cfg.ReadAheadChunks < 0:
		fixedAhead = -1
	case cfg.ReadAheadChunks > 0:
		fixedAhead = int64(cfg.ReadAheadChunks) * run
	}
	return maxRunBlocks, conns, fixedAhead
}

// isStored reports a film that lies on the disk as a whole. It needs nothing from
// its provider, so a pause there does not keep it from playing. The cache knows how
// much it holds of the film, as a kept file is counted by itself (Payload.cachePart);
// asking for every block would be too much for a Play. The first block tells whether
// it is this file.
func (e *Engine) isStored(releaseID string, p Payload) bool {
	disk, ok := e.cache.(core.SegmentPartSize)
	size := p.streamSize()
	if !ok || size <= 0 {
		return false
	}
	if releaseID == "" {
		releaseID = healthKey(p)
	}
	blocks := (size + e.block - 1) / e.block
	tag, head := p.fileTag(), core.PartSegment(p.cachePart(), 0)
	want := size + blocks*int64(len(tag)) // diskPut
	if all, can := e.cache.(interface{ ReleaseBytes(string) int64 }); can && all.ReleaseBytes(releaseID) < want {
		return false // both files together are less, and that is one row to read
	}
	if disk.PartBytes(releaseID, head) != want {
		return false
	}
	var first []byte
	if peek, can := e.cache.(segmentPeeker); can {
		first, _, ok = peek.Peek(releaseID, head, len(tag))
	} else {
		first, ok = e.cache.Get(releaseID, head)
	}
	return ok && bytes.HasPrefix(first, tag[:])
}

func (s *Service) isStored(p Payload) bool {
	s.mediaPausedMu.RLock()
	e := s.mediaEngine
	s.mediaPausedMu.RUnlock()
	return e != nil && e.isStored(p.ReleaseID, p)
}

// Open implements core.Engine. With a fresh link already known (the usual
// case after a detail-page prewarm) it makes no provider API call and no
// request: the first read is served from the cache or one range GET.
func (e *Engine) Open(ctx context.Context, releaseID string, payload []byte) (core.MediaSource, error) {
	if !IsPayload(payload) {
		return e.inner.Open(ctx, releaseID, payload)
	}
	f, err := e.acquireFile(ctx, releaseID, payload)
	if err != nil {
		return nil, err
	}
	s := &httpSource{
		f: f, last: -2,
		priority: func() bool { return callerUrgent(ctx) },
		addFrom:  ctx,
	}
	p, _ := f.payload()
	if err := e.checkMediaPause(p.Provider, p.URL); err != nil && !e.isStored(f.id, p) {
		e.releaseFile(f)
		return nil, err
	}
	if pressedPlay(ctx) {
		if err := f.askPausedTorBox(ctx); err != nil {
			e.releaseFile(f)
			return nil, err
		}
	}
	if !p.IsDirect() && !p.IsPluginProvider() {
		s.speedAccount = e.svc.entryByID(p.Provider)
	}
	s.own = new(ownBlocks)
	lifetime, stop := context.WithCancel(context.WithValue(f.ctx, ownBlocksKey{}, s.own))
	s.ctx, s.cancel = context.WithValue(lifetime, runSourceKey{}, lifetime), stop
	s.raCtx, s.raCancel = newSeekEpoch(s.ctx)
	if p.isCompressedZip() {
		return &zipCompressedSource{
			httpSource: s,
			name:       p.Name(),
			method:     p.Zip.Method,
			uncompSize: p.Size,
			crc32:      p.Zip.CRC32,
		}, nil
	}
	if openTailPrefetchAllowed(ctx) {
		s.tailPrefetchDeferred = deferMP4Tail(ctx, p.Name())
		if !s.tailPrefetchDeferred {
			e.startTailPrefetch(s.ctx, f)
		}
	}
	return s, nil
}

// zipCompressedSource wraps an httpSource streaming the compressed byte extent of
// a single member inside a provider's server-side ZIP archive so callers that
// support archive extraction (kindstream) can inflate and verify it.
type zipCompressedSource struct {
	*httpSource
	name       string
	method     uint16
	uncompSize int64
	crc32      uint32
}

func (z *zipCompressedSource) CompressedZipMember() (name string, method uint16, uncompressedSize int64, expectedCRC32 uint32) {
	return z.name, z.method, z.uncompSize, z.crc32
}

// Prefetch implements core.Engine. For a debrid payload it pulls
// [offset, offset+length) into the segment cache; from offset 0 it also
// pulls the file's tail, where MKV Cues and MP4 moov usually live, so the
// container index is warm too.
func (e *Engine) Prefetch(ctx context.Context, releaseID string, payload []byte, offset, length int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !IsPayload(payload) {
		return e.inner.Prefetch(ctx, releaseID, payload, offset, length)
	}
	f, err := e.acquireFile(ctx, releaseID, payload)
	if err != nil {
		return err
	}
	defer e.releaseFile(f)
	if offset < 0 {
		offset = 0
	}
	end := min(offset+length, f.size)
	ranges := [][2]int64{{offset, end}}
	if offset == 0 && f.size > end {
		ranges = append(ranges, [2]int64{max(end, f.size-tailPrefetchBytes), f.size})
	}
	return f.prefetch(ctx, ranges)
}

// ListFiles forwards NZB release file listing (exact decoded sizes via PAR2/yEnc
// when available) to the wrapped streaming engine.
func (e *Engine) ListFiles(ctx context.Context, releaseID string, nzbData []byte) ([]core.ReleaseFile, error) {
	if lister, ok := e.inner.(interface {
		ListFiles(context.Context, string, []byte) ([]core.ReleaseFile, error)
	}); ok {
		return lister.ListFiles(ctx, releaseID, nzbData)
	}
	return nil, core.ErrNotAvailable
}

// ListFilesWith forwards NZB release file listing with an opt-in to skip the
// content probe to the wrapped streaming engine.
func (e *Engine) ListFilesWith(ctx context.Context, releaseID string, nzbData []byte, skipProbe bool) ([]core.ReleaseFile, core.ReleaseListStats, error) {
	if lister, ok := e.inner.(interface {
		ListFilesWith(context.Context, string, []byte, bool) ([]core.ReleaseFile, core.ReleaseListStats, error)
	}); ok {
		return lister.ListFilesWith(ctx, releaseID, nzbData, skipProbe)
	}
	return nil, core.ReleaseListStats{}, core.ErrNotAvailable
}

// ListArchiveMembers forwards bounded NZB archive member listing (RAR, 7z, ZIP)
// to the wrapped streaming engine.
func (e *Engine) ListArchiveMembers(ctx context.Context, nzbData []byte) (map[int][]core.ReleaseMember, error) {
	if IsPayload(nzbData) {
		return nil, core.ErrNotAvailable
	}
	if lister, ok := e.inner.(interface {
		ListArchiveMembers(context.Context, []byte) (map[int][]core.ReleaseMember, error)
	}); ok {
		return lister.ListArchiveMembers(ctx, nzbData)
	}
	return nil, core.ErrNotAvailable
}

// NameFiles forwards PAR2/yEnc obfuscated file naming to the wrapped streaming
// engine.
func (e *Engine) NameFiles(ctx context.Context, releaseID string, nzbData []byte) ([]byte, error) {
	if namer, ok := e.inner.(PackNamer); ok {
		return namer.NameFiles(ctx, releaseID, nzbData)
	}
	return nil, core.ErrNotAvailable
}

// CheckArticles forwards bounded Usenet article availability checks to the
// wrapped streaming engine.
func (e *Engine) CheckArticles(ctx context.Context, releaseID string, nzbData []byte) (core.UsenetCheckResult, error) {
	if checker, ok := e.inner.(interface {
		CheckArticles(context.Context, string, []byte) (core.UsenetCheckResult, error)
	}); ok {
		return checker.CheckArticles(ctx, releaseID, nzbData)
	}
	return core.UsenetCheckResult{}, core.ErrNotAvailable
}

// CheckFileArticles forwards a targeted article check to the streaming engine.
func (e *Engine) CheckFileArticles(ctx context.Context, releaseID string, nzbData []byte, target *core.ReleaseTarget) (core.UsenetCheckResult, error) {
	if checker, ok := e.inner.(interface {
		CheckFileArticles(context.Context, string, []byte, *core.ReleaseTarget) (core.UsenetCheckResult, error)
	}); ok {
		return checker.CheckFileArticles(ctx, releaseID, nzbData, target)
	}
	return core.UsenetCheckResult{}, core.ErrNotAvailable
}

// OpenForProbe opens a debrid descriptor for metadata reads or forwards an NZB.
func (e *Engine) OpenForProbe(ctx context.Context, releaseID string, data []byte) (core.MediaSource, error) {
	if IsPayload(data) {
		src, err := e.Open(ctx, releaseID, data)
		if remote, ok := src.(*httpSource); ok && !deferMP4Tail(ctx, remote.Name()) && !core.IsUnattendedMedia(ctx) &&
			!core.IsBackgroundCheck(ctx) && !core.IsBackgroundAnalysis(ctx) && !core.IsSubtitleRead(ctx) {
			e.startTailPrefetch(remote.ctx, remote.f)
		}
		return src, err
	}
	if opener, ok := e.inner.(core.NZBProbeOpener); ok {
		return opener.OpenForProbe(ctx, releaseID, data)
	}
	return nil, core.ErrNotAvailable
}

// Check implements core.HealthChecker. For a debrid payload it confirms a
// direct link is obtainable and that a range request answers 206 with the
// expected size, caching the head block it read; others go to the inner
// checker.
func (e *Engine) Check(ctx context.Context, payload []byte) (bool, error) {
	return e.CheckRelease(ctx, "", payload)
}

// CheckRelease is Check with the release ID, passed through to the inner
// checker for Usenet payloads so its reads are cached under that ID.
// Implements core.ReleaseHealthChecker.
func (e *Engine) CheckRelease(ctx context.Context, releaseID string, payload []byte) (ok bool, resultErr error) {
	if !IsPayload(payload) {
		if e.inHC == nil {
			return true, nil
		}
		return core.CheckReleaseHealth(ctx, e.inHC, releaseID, payload)
	}
	p, err := DecodePayload(payload)
	if err != nil {
		return false, fmt.Errorf("%w: %v", core.ErrReleaseRejected, err)
	}
	key := releaseID
	if key == "" {
		key = healthKey(p)
	}
	provID := releaseID
	if provID == "" {
		provID = p.ReleaseID
	}
	if rec, ok := e.cache.(core.CacheProvenanceRecorder); ok && provID != "" {
		rec.RecordProvenance(core.CacheProvenance{ReleaseID: provID, File: p.Name(), Size: p.Size, Source: p.Release, Origin: payloadOrigin(p), Cause: core.CacheCauseQualityCheck})
	}
	// Use the caller's release id when supplied, else fall back to the
	// payload's release id so cached head/tail blocks land where Open looks.
	start := time.Now()
	var open time.Duration
	fromDisk := false // nothing was learned about the provider's copy
	defer func() {
		if !fromDisk {
			e.svc.recordVaultCheck(ctx, p, ok, resultErr)
		}
		e.log.DebugContext(ctx, "debrid health check", "release", key,
			"open", open, "head", time.Since(start)-open, "ok", ok && resultErr == nil)
	}()
	f, err := e.acquireFile(ctx, key, payload)
	open = time.Since(start)
	if err != nil {
		return false, err
	}
	defer e.releaseFile(f)
	if core.IsBackgroundCheck(ctx) || core.IsUnattendedMedia(ctx) ||
		core.IsBackgroundAnalysis(ctx) || core.IsSubtitleRead(ctx) {
		// Keep budget and cancellation on this request instead of starting a
		// shared durable block fetch with the engine lifetime.
		body, _, served, err := f.rangeGet(ctx, 0, min(f.size-1, 65535), false)
		if err != nil {
			return false, err
		}
		defer body.Close()
		_, err = io.CopyN(io.Discard, body, min(f.size, 65536))
		if err == nil && served.host != "" {
			f.e.recent.record(served.provider, served.host, f.e.now()) // a sample delivered whole counts
		}
		return err == nil, err
	}
	// Start the container index while the range check proves the link.
	// The warm-up shares the same file cache and only publishes metadata.
	if hook := core.PlanReady(ctx); hook != nil && core.ExplicitPlay(ctx) && releaseID != "" &&
		!p.isCompressedZip() && ctx.Err() == nil {
		if verdict := hook(releaseID, payload, time.Since(start)); verdict != nil {
			defer func() { verdict(ok && resultErr == nil, time.Since(start)) }()
		}
	}
	if core.PlanReady(ctx) == nil || !core.ExplicitPlay(ctx) || !IsMP4Name(p.Name()) {
		e.startTailPrefetch(f.ctx, f)
	}
	// A film that lies on the disk as a whole plays from there: a Play has no
	// link to prove. Other checks ask about the provider's copy.
	if held, _ := f.payload(); core.AttendedPlay(ctx) && e.isStored(f.id, held) {
		fromDisk = true
		return true, nil
	}
	// With the head already cached, a 1-byte range request still proves the
	// link serves this file (Content-Range carries its size), so a check
	// never passes on cached bytes alone.
	if cached, fl := f.lookup(0); cached && fl == nil {
		body, _, _, err := f.rangeGet(ctx, 0, 0, true)
		if err != nil {
			return false, err
		}
		// Drain the 1-byte body to EOF so http.Transport keeps the warm
		// TCP+TLS connection in its idle pool for the immediately following Open.
		_, _ = io.Copy(io.Discard, io.LimitReader(body, 2))
		body.Close()
		return true, nil
	}
	// The check waits for block 0 only, but its one request covers the
	// pinned head: the probe and the first media read need the next blocks
	// right after, and on a fresh link each new request costs a CDN first
	// byte (0.3–0.7 s on TorBox, measured on the lab). The rest of the run
	// arrives on the same connection while the resolver finishes.
	if _, err := f.block(ctx, 0, fetchDurable, max(1, pinnedHeadBytes/f.e.block), nil, nil); err != nil {
		return false, err
	}
	return true, nil
}

type deferredMP4TailKey struct{}

// WithDeferredMP4Tail leaves tail prefetch to the generation after probing.
func WithDeferredMP4Tail(ctx context.Context) context.Context {
	return context.WithValue(ctx, deferredMP4TailKey{}, true)
}

func deferMP4Tail(ctx context.Context, name string) bool {
	deferTail, _ := ctx.Value(deferredMP4TailKey{}).(bool)
	return deferTail && IsMP4Name(name)
}

func IsMP4Name(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".mp4", ".m4v", ".mov":
		return true
	}
	return false
}

func openTailPrefetchAllowed(ctx context.Context) bool {
	if core.IsUnattendedMedia(ctx) || core.IsBackgroundAnalysis(ctx) || core.IsBackgroundCheck(ctx) || core.IsSubtitleRead(ctx) {
		return false
	}
	return core.ExplicitPlay(ctx) || core.IsPlaybackDelivery(ctx) ||
		core.IndexerPurpose(ctx) == core.IndexerPurposePlayback ||
		core.OnDemandPlayFrom(ctx) != nil
}

// startTailPrefetch launches a single best-effort background prefetch of the
// file's tail (where MKV Cues and MP4 moov live) so container index reads hit
// warm cache instead of paying a cold CDN round trip after Open.
func (e *Engine) startTailPrefetch(ctx context.Context, f *remoteFile) {
	if ctx.Err() != nil || f.size <= pinnedHeadBytes || e.passThrough() {
		return
	}
	if e.svc != nil {
		if _, _, fixedAhead := e.tuning(); fixedAhead < 0 {
			return
		}
	}
	if p, _ := f.payload(); p.isCompressedZip() {
		return
	}
	lastBlock := (f.size - 1) / e.block
	if f.present(lastBlock) {
		return
	}
	if !f.tailPrefetched.CompareAndSwap(false, true) {
		return
	}
	e.mu.Lock()
	if e.closed || e.ctx.Err() != nil {
		e.mu.Unlock()
		return
	}
	e.refLocked(f)
	f.lastUsed = e.now()
	e.wg.Add(1)
	e.mu.Unlock()
	start := max(pinnedHeadBytes, f.size-tailPrefetchBytes)
	end := f.size
	go func() {
		defer e.wg.Done()
		defer e.releaseFile(f)
		pctx, cancel := context.WithTimeout(context.WithValue(core.WithReadOrigin(ctx, "debrid.tail", "container index"), tailPrefetchKey{}, true), tailPrefetchTimeout)
		defer cancel()
		_ = f.prefetch(pctx, [][2]int64{{start, end}})
		if ctx.Err() != nil {
			// A later viewer can warm the tail if this one left early.
			f.tailPrefetched.Store(false)
		}
	}()
}

// healthKey is the file key used without a caller-supplied release id.
func healthKey(p Payload) string {
	if p.ReleaseID != "" {
		return p.ReleaseID
	}
	return "debrid-" + p.Key
}

// acquireFile returns the shared state for a release's file, refreshing
// its link only when the known one is stale. A film that lies on the disk as a
// whole is read from there and gets no link.
func (e *Engine) acquireFile(ctx context.Context, releaseID string, payload []byte) (*remoteFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := DecodePayload(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", core.ErrReleaseRejected, err)
	}
	if !p.IsDirect() && !p.IsPluginProvider() && !config.DebridKindAllowed(p.Kind) {
		return nil, fmt.Errorf("debrid: provider kind %q is disabled by operator policy: %w", p.Kind, core.ErrSourceUnavailable)
	}
	if p.Target != nil && p.Path != "" && (!fileIdentityMatches(File{Path: p.Path}, p.Target) || !chosenFileMatchesTarget(p.Path, p.Target)) {
		return nil, fmt.Errorf("debrid: payload file %q does not match target episode: %w", p.Path, core.ErrReleaseRejected)
	}
	if e.svc != nil && !p.IsPluginProvider() && !e.svc.safeProviderPayloadLinks(p) {
		// Older payloads may name a file correctly but carry a link that no
		// longer passes admission. Keep the identity for a fresh relink.
		p.URL, p.Link, p.ProviderLinkProof, p.TorBoxTokenHost = "", "", "", ""
	}
	if core.IsUnattendedMedia(ctx) {
		if err := e.checkBackgroundMediaPause(p.Provider, p.URL); err != nil {
			return nil, err
		}
	}
	if e.svc != nil && p.Provider != "" {
		if account := e.svc.entryByID(p.Provider); account != nil && account.api != nil {
			if err := account.api.cooldown(); err != nil && !e.isStored(releaseID, p) {
				account.api.throttleImpact(ctx, err)
				return nil, fmt.Errorf("%w: %w: %w", err, core.ErrSourceUnavailable, ErrRateLimited)
			}
		}
	}
	if !e.svc.reusePlayTrial(ctx, p, false) {
		return nil, ErrGone
	}
	if releaseID == "" {
		releaseID = healthKey(p)
	}
	e.mu.Lock()
	for done := e.clearingDisk[releaseID]; done != nil; done = e.clearingDisk[releaseID] {
		e.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		e.mu.Lock()
	}
	e.trimLocked()
	key := p.engineKey(releaseID)
	f := e.files[key]
	if f == nil || f.tag != p.fileTag() {
		if f != nil && f.refs <= 0 {
			f.dropMemory()
			f.cancel()
		}
		f = e.newFile(releaseID, p)
		e.files[key] = f
	} else {
		f.adopt(p)
		f.mu.Lock()
		f.closed = false // still inside e.mu: the revive is atomic to every f.mu observer, not merely ordered after it
		f.mu.Unlock()
	}
	if f.refs == 0 {
		e.memoryFiles.Add(1)
		f.bmu.Lock()
		f.memoryIdle = false
		f.bmu.Unlock()
	}
	e.refLocked(f)
	first := f.refs == 1
	f.lastUsed = e.now()
	e.mu.Unlock()
	if first {
		e.kickLeases()
	}
	// Again now that the file counts as open: a removal checked before it
	// did either stops here or has already left.
	now, _ := f.payload()
	if !e.svc.takeUpOpen(p.Kind, p.Provider, p.TorrentID, p.Held) || now.TorrentID != p.TorrentID && !e.svc.takeUpOpen(now.Kind, now.Provider, now.TorrentID, now.Held) {
		f.mu.Lock()
		f.discardWhenIdle = true
		f.mu.Unlock()
		e.releaseFile(f)
		return nil, ErrGone
	}
	if e.isStored(f.id, now) {
		return f, nil
	}
	if _, _, err := f.link(ctx, false); err != nil {
		f.mu.Lock()
		f.discardWhenIdle = true
		f.mu.Unlock()
		e.releaseFile(f)
		return nil, err
	}
	return f, nil
}

// refLocked counts one more reader of f. e.reading has every file being
// read, also one another file has replaced in e.files.
func (e *Engine) refLocked(f *remoteFile) {
	f.refs++
	e.openFiles[f.id]++
	if e.reading == nil {
		e.reading = make(map[*remoteFile]struct{})
	}
	e.reading[f] = struct{}{}
}

func (e *Engine) releaseFile(f *remoteFile) {
	e.mu.Lock()
	f.refs--
	e.openFiles[f.id]--
	if e.openFiles[f.id] == 0 {
		delete(e.openFiles, f.id)
	}
	f.lastUsed = e.now()
	idle := f.refs <= 0
	if idle {
		delete(e.reading, f)
	}
	// A file replaced while in use (its payload named another file) is no
	// longer in e.files, so trimming never reaches it: end it here.
	replaced := idle && e.files[f.key] != f
	var discard bool
	if idle {
		e.memoryFiles.Add(-1)
		f.clearHistory()
		// The transition completes inside e.mu: acquireFile revives files
		// under the same lock, so a concurrent reopen can neither slip a
		// closed stamp onto the revived file nor dodge it.
		f.mu.Lock()
		f.closed = true // stream close ends background hunts before trim cancels f.ctx
		discard = f.discardWhenIdle || e.now().Before(f.mediaPause.until)
		if discard && !replaced {
			delete(e.files, f.key)
		}
		if f.pl.noCache {
			f.pl.URL, f.pl.ProviderLinkProof = "", ""
		}
		if f.huntCancel != nil {
			f.huntCancel()
			f.huntCancel = nil
		}
		f.mu.Unlock()
		// The shared RAM cache and disk cache still hold reusable blocks.
		// Idle files must not pin an additional copy outside that budget.
		f.bmu.Lock()
		f.memoryIdle = true
		f.mem.Clear()
		f.text = nil
		f.edges = nil
		f.edgeBytes = 0
		f.bmu.Unlock()
		e.trimLocked()
	}
	e.mu.Unlock()
	if replaced || discard {
		f.cancel()
	}
	if idle {
		e.kickLeases()
	}
}

// trimLocked forgets files idle for a while (their blocks stay on disk).
func (e *Engine) trimLocked() {
	now := e.now()
	idle := make([]*remoteFile, 0, maxIdleFiles)
	for id, f := range e.files {
		if f.refs > 0 {
			continue
		}
		if now.Sub(f.lastUsed) > idleFileTTL {
			f.cancel()
			f.dropMemory()
			delete(e.files, id)
			continue
		}
		idle = append(idle, f)
	}
	if len(idle) > maxIdleFiles {
		slices.SortFunc(idle, func(a, b *remoteFile) int { return a.lastUsed.Compare(b.lastUsed) })
		for _, f := range idle[:len(idle)-maxIdleFiles] {
			f.cancel()
			f.dropMemory()
			delete(e.files, f.key)
		}
	}
}

// ---------------------------------------------------------------------------
// Shared per-file state.

type fetchMode int

const (
	fetchUrgent    fetchMode = iota // a reader is waiting: hedged, may use every connection
	fetchReadAhead                  // speculative; cancelled by seeks
	fetchPrefetch                   // background warm-up; disk only
	fetchDurable                    // urgent, one request for the head of a film (health checks)
	fetchMetadata                   // container index/metadata reads: single-conn, no hedge
	fetchEdgeProbe
	fetchSpeedProbe
)

func (m fetchMode) String() string {
	switch m {
	case fetchUrgent:
		return "demand"
	case fetchReadAhead:
		return "read-ahead"
	case fetchPrefetch:
		return "prefetch"
	case fetchDurable:
		return "health-check"
	case fetchMetadata:
		return "metadata"
	case fetchEdgeProbe:
		return "edge-probe"
	case fetchSpeedProbe:
		return "speed-probe"
	}
	return "unknown"
}

type blockFlight struct {
	transfer     *core.SourceTransfer // shared by the HTTP request for the run
	done         chan struct{}
	received     atomic.Bool // head block was fully read, even if cache publication is pending
	data         []byte
	prefix       []byte // incomplete block available after a cancelled warm run
	err          error
	mode         fetchMode
	end          int64        // exclusive registered run bound for cancellation
	first        int64        // run start
	reserve      *reserveRun  // the playback reserve that brings this block
	run          *reserveRun  // or a direct play's request, whose rest others can take
	lane         *blockFlight // guarded by bmu: a direct play's own request for this reserved block
	moved        bool         // the block is on its way in another request: ask again at once
	laneErr      error        // why a lane beside a reserve failed
	demand       *atomic.Bool // shared by the run: a viewer joined its queued range
	capWait      *capWaitRecord
	stopBatch    context.CancelFunc // retires a long speculative run for disjoint demand
	stopWarm     context.CancelFunc // shared by a speculative warm run
	encoderWarm  *warmTransfer      // shared by a planned encoder range
	tailPrefetch bool               // bounded EOF index prefetch: join instead of stealing
	unattended   bool               // a viewer must retry independently if this run is throttled
}

// behind reports whether demand would have to wait for earlier blocks.
func (fl *blockFlight) behind(idx int64) bool {
	if fl.reserve != nil {
		return fl.reserve.next.Load() < idx
	}
	return fl.first < idx
}

// warmTransfer bounds the time a viewer waits without block progress.
// A trickling connection cannot keep the run alive with individual bytes.
type warmTransfer struct {
	ctx      context.Context
	stop     context.CancelFunc
	started  time.Time
	progress atomic.Int64 // monotonic nanoseconds since started
	stalled  atomic.Bool
}

func (w *warmTransfer) watch(done <-chan struct{}) func() {
	ctx, stop := context.WithCancel(w.ctx)
	joined := time.Since(w.started)
	timer := time.NewTimer(warmDemandWait)
	go func() {
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-timer.C:
				select {
				case <-ctx.Done():
					return
				case <-done:
					return
				default:
				}
				last := max(joined, time.Duration(w.progress.Load()))
				if remaining := warmDemandWait - (time.Since(w.started) - last); remaining > 0 {
					timer.Reset(remaining)
					continue
				}
				w.stalled.Store(true)
				w.stop()
				return
			}
		}
	}()
	return stop
}

type warmAdmission struct {
	ctx      context.Context
	preempt  context.CancelFunc
	demand   *atomic.Bool
	released chan struct{}
}

type remoteFile struct {
	delivery playbackDelivery
	silence  silenceClock
	analysis analysisCounters
	e        *Engine
	id       string
	key      string // its place in Engine.files (engineKey)
	tag      [8]byte
	part     int // of the release's cache (Payload.cachePart)
	size     int64
	nblocks  int64
	ctx      context.Context
	cancel   context.CancelFunc

	// guarded by Engine.mu
	refs     int
	lastUsed time.Time

	linkOnce        sync.Once
	linkGate        chan struct{} // serializes refreshes
	heldFailures    atomic.Int64  // failed renewals of a held link, counted under linkGate
	heldErr         error         // the last of them, guarded by linkGate
	mu              sync.Mutex
	pl              Payload
	addonChanged    chan struct{} // closed when the verified add-on target changes
	gen             int
	spanHost        string // last edge serving ranges for spanGen
	spanGen         int
	expiredGen      int          // guarded by mu, like gen
	expiredAt       time.Time    // first rejection of expiredGen, guarded by mu
	expiryAttempts  [2]time.Time // guarded by linkGate, oldest first
	expiryRetryAt   time.Time    // suppresses renewal after failure, guarded by linkGate
	torBoxHoldUntil time.Time    // retryable renewal failure only, guarded by linkGate
	serverErrors    serverErrors
	torBoxRenewals  int  // since the last working media response, guarded by mu
	torBoxEdgeTried bool // one alternate-edge probe per recovery, guarded by mu
	hasMedia        atomic.Bool
	linkFails       int                  // link generations that failed in a row
	failedGen       int                  // last generation counted in linkFails (-1 = none)
	replayAt        time.Time            // replay probes have their own pacing, independent of API backoff
	edgeProbeAfter  map[string]time.Time // failed probes are specific to this file and signed URL
	// Degraded-route state: a replay adopted on degraded evidence rides
	// a route whose flow is unproven, and discovery is the bounded hunt
	// for a route that proves it, under these guards by f.mu.
	routeDegraded   bool               // the current route earned only probeDegraded evidence
	discoverLeft    int                // discovery waves this degraded route may still ask for
	discovering     bool               // single flight: a kick while a wave runs never queues
	discovered      map[string]bool    // candidates this exploration already probed, so waves progress explicitly
	closed          bool               // stream released; background hunts end at it even before trim cancels f.ctx
	huntCancel      context.CancelFunc // ends an in-flight discovery exploration at a lifecycle transition; nil when none runs
	huntSeq         int64              // identity of the registered flight, so only it may retire its own handle
	degradedFrom    string             // the host the degraded route replaced; the hunt excludes it like a replay wave does
	replayURL       string             // a newly signed link may be probed immediately
	edgeCursorKey   string             // provider whose candidates were last probed for this file
	edgeCursorHost  string             // last actual probe; next wave starts after this host
	rerouteAt       time.Time          // next link-regeneration wave allowed after a host failure
	rerouteSem      chan struct{}      // one reroute wave at a time; waiters reuse its result
	discardWhenIdle bool
	mediaHealthyKey string // a shared cooldown must not interrupt another healthy file
	mediaPauseKey   string
	mediaPause      mediaPause

	delivered      *lru.Cache[int64, struct{}] // guarded by Engine.historyMu
	bmu            sync.Mutex
	flights        map[int64]*blockFlight
	writing        map[int64]*blockWrite // on their way to the disk
	mem            *lru.Cache[int64, []byte]
	text           *lru.Cache[int64, []byte] // of a text's run without a disk cache, until its reader comes; guarded by bmu
	memoryIdle     bool                      // prevents late fetch completion from refilling a closed file
	edgeBytes      int64
	edges          map[int64][]byte // bounded head/tail, retained independently of streaming LRU
	stored         map[int64]bool
	tput           float64 // bytes/s EWMA
	liveSpeed      float64 // bytes/s of a running request in its last seconds
	liveAt         time.Time
	ttfbs          [32]time.Duration // bounded recent successful range TTFBs
	ttfbNext       uint64
	runCount       int                             // scheduled runs, including admission waits; guarded by bmu
	warmRuns       map[*warmTransfer]warmAdmission // guarded by bmu
	playback       atomic.Int64                    // live source handles that have served foreground reads
	bitrateFloor   atomic.Int64                    // peak media bytes/s, supplied by playback after probing
	tailPrefetched atomic.Bool                     // at most one background tail prefetch per remoteFile

	conns       chan struct{} // all requests
	raSlots     chan struct{} // ordinary read-ahead and prefetch reserve an urgent connection
	sustainSlot chan struct{} // playback alone may borrow the reserved connection

	// yieldSig is closed when an urgent seek is in flight so prefetch and
	// read-ahead abandon their connections instead of filling toward the
	// new offset. Recreated when the last urgent seek ends.
	urgentMu   sync.Mutex
	urgentWait int
	yieldSig   chan struct{}
}

func (e *Engine) newFile(id string, p Payload) *remoteFile {
	_, conns, _ := e.tuning()
	size := p.streamSize()
	f := &remoteFile{e: e, id: id, key: p.engineKey(id), tag: p.fileTag(), part: p.cachePart(), size: size, pl: p,
		flights: map[int64]*blockFlight{}, mem: lru.New(lru.Options[int64, []byte]{MaxEntries: memBlocksPerFile, Cost: blockMemoryCost}), stored: map[int64]bool{}, failedGen: -1, expiredGen: -1,
		conns: make(chan struct{}, conns), raSlots: make(chan struct{}, max(1, conns-1)),
		sustainSlot: make(chan struct{}, 1), yieldSig: make(chan struct{}), rerouteSem: make(chan struct{}, 1)}
	f.nblocks = (size + e.block - 1) / e.block
	f.ctx, f.cancel = context.WithCancel(e.ctx)
	return f
}

func (f *remoteFile) beginUrgentSeek() {
	f.urgentMu.Lock()
	f.urgentWait++
	if f.urgentWait == 1 {
		close(f.yieldSig)
	}
	f.urgentMu.Unlock()
}

func (f *remoteFile) endUrgentSeek() {
	f.urgentMu.Lock()
	f.urgentWait--
	if f.urgentWait == 0 {
		f.yieldSig = make(chan struct{})
	}
	f.urgentMu.Unlock()
}

// yieldCtx is cancelled when an urgent seek arrives so a prefetch or
// read-ahead range GET drops its connection instead of blocking it.
func (f *remoteFile) yieldCtx(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	f.urgentMu.Lock()
	wait, sig := f.urgentWait, f.yieldSig
	f.urgentMu.Unlock()
	if wait > 0 {
		cancel()
		return ctx, cancel
	}
	go func() {
		select {
		case <-sig:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// adopt takes a fresher link from a payload handed in by a caller.
// endHuntLocked detaches the file's in-flight discovery exploration; the
// caller holds f.mu and invokes the result, if non-nil, after unlocking.
// Generation replacement retires the old hunt whichever path produced it.
// freshVisit snapshots the exploration's visited set, minting the map on
// first use so waves progress explicitly.
func (f *remoteFile) freshVisit() map[string]bool {
	if f.discovered == nil {
		f.discovered = make(map[string]bool)
	}
	return f.discovered
}

func (f *remoteFile) endHuntLocked() context.CancelFunc {
	hunt := f.huntCancel
	f.huntCancel = nil
	f.huntSeq++ // a retired flight can never retire the handle, and neither can a stale one
	return hunt
}

func (f *remoteFile) adopt(p Payload) {
	f.mu.Lock()
	if f.pl.AddonStream == nil {
		f.pl.AddonStream = p.AddonStream
	}
	var hunt context.CancelFunc
	if p.URL != "" && p.Expires.After(f.pl.Expires) {
		hunt = f.endHuntLocked()
		// The newer link may come from another provider or a re-added
		// torrent: take its identity with it, so refreshes and timings go
		// to the right place.
		f.pl.URL, f.pl.Expires, f.pl.RefreshAt, f.pl.noCache = p.URL, p.Expires, p.RefreshAt, p.noCache
		f.pl.ProviderLinkProof, f.pl.TorBoxTokenHost = p.ProviderLinkProof, p.TorBoxTokenHost
		f.pl.Provider, f.pl.Kind, f.pl.TorrentID, f.pl.FileID, f.pl.Link, f.pl.Zip = p.Provider, p.Kind, p.TorrentID, p.FileID, p.Link, p.Zip
		f.pl.Redirectable, f.pl.PlainAddonStream = p.Redirectable, p.PlainAddonStream
		f.pl.MediaLink, f.pl.PluginStream, f.pl.StreamProvider = p.MediaLink, p.PluginStream, p.StreamProvider
		f.pl.Headers, f.pl.Origin, f.pl.DisplayOrigin = p.Headers, p.Origin, p.DisplayOrigin
		f.pl.DirectRedirectUnsafe, f.pl.directUnresolved = p.DirectRedirectUnsafe, p.directUnresolved
		f.pl.OnReplayEdge = p.OnReplayEdge // a provider link arrives unmarked; a resumed replay stays marked
		f.routeDegraded = false            // the provider's new route answers for itself; any old hunt is moot
		f.gen++
	} else {
		hunt = nil
	}
	f.mu.Unlock()
	if hunt != nil {
		hunt()
	}
}

func (f *remoteFile) name() string { p, _ := f.payload(); return p.Name() }

func (f *remoteFile) payload() (Payload, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pl, f.gen
}

func (f *remoteFile) lockLink(ctx context.Context) error {
	f.linkOnce.Do(func() { f.linkGate = make(chan struct{}, 1) })
	select {
	case f.linkGate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-f.linkGate
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A soft refresh must not interrupt a working media URL while the account
// API refuses new requests. Hard expiry and actual link failures still relink.
func (f *remoteFile) usableMediaLink(p Payload) bool {
	if !f.currentTorBoxLink(p) {
		return false
	}
	if f.e.svc.fresh(p) {
		return true
	}
	if p.URL == "" || f.e.svc.expired(p) {
		return false
	}
	f.mu.Lock()
	healthy := f.mediaHealthyKey == mediaPauseKey(p.Provider, p.URL)
	f.mu.Unlock()
	return healthy && f.e.accountCooldown(p.Provider) != nil
}

func (f *remoteFile) currentTorBoxLink(p Payload) bool {
	return !torBoxTokenPayload(p) || f.e.svc.hasProviderLinkProof(p)
}

// link returns the file's current link as one snapshot (its URL, provider
// account and replay marker travel together), refreshing when the current
// one is stale or (force) failed at generation gen.
func (f *remoteFile) link(ctx context.Context, force bool, gen ...int) (Payload, int, error) {
	return f.linkWithRecovery(ctx, force, nil, gen...)
}

type deadHostRecovery struct {
	failed string
	start  int64
}

func (f *remoteFile) linkWithRecovery(ctx context.Context, force bool, recovery *deadHostRecovery, gen ...int) (Payload, int, error) {
	p, g, expired := f.linkSnapshot()
	if err := ctx.Err(); err != nil {
		return p, g, err
	}
	if !p.IsDirect() && !p.IsPluginProvider() {
		if err := f.e.accountMediaRefusal(p.Provider); err != nil {
			return p, g, err
		}
	}
	if !force && !expired && f.usableMediaLink(p) {
		return p, g, nil
	}
	if core.IsSubtitleRead(ctx) {
		if p.URL != "" && !force && !expired && !f.e.svc.expired(p) && f.currentTorBoxLink(p) {
			return p, g, nil
		}
		return p, g, core.ErrNotAvailable
	}
	failures := f.heldFailures.Load()
	if err := f.lockLink(ctx); err != nil {
		return p, g, err
	}
	defer func() { <-f.linkGate }()
	p, g, expired = f.linkSnapshot()
	current := f.currentTorBoxLink(p)
	if current && !expired && (force && len(gen) > 0 && g != gen[0] || !force && f.usableMediaLink(p)) {
		return p, g, nil
	}
	if f.heldFailures.Load() != failures {
		// A renewal failed while this reader waited for it. That is its answer
		// too: the item is not read again at once for each of them.
		return Payload{}, g, f.heldErr
	}
	if isAnalysisRead(ctx) {
		if err := f.e.svc.checkAnalysisAccount(p.Provider); err != nil {
			return p, g, err
		}
	}
	var out Payload
	var err error
	if !current {
		stale := p
		stale.URL, stale.Link, stale.ProviderLinkProof, stale.TorBoxTokenHost = "", "", "", ""
		out, err = f.e.svc.Refresh(ctx, stale, true)
	} else if recovery != nil && !(expired && f.torBoxMidPlay(p)) {
		out, err = f.refreshDeadHostLink(ctx, p, *recovery)
	} else if expired {
		out, err = f.renewExpiredLink(ctx, p)
	} else {
		out, err = f.e.svc.Refresh(ctx, p, force)
	}
	if err != nil {
		if !force && !expired && ctx.Err() == nil && f.usableMediaLink(p) {
			return p, g, nil
		}
		if p.Held && ctx.Err() == nil {
			// Another open of the same item may have brought a newer link
			// while this renewal ran.
			if newer, ng, old := f.linkSnapshot(); ng != g && !old && f.usableMediaLink(newer) {
				return newer, ng, nil
			}
		}
		// What came of asking the provider is the others' answer too, a
		// provider that did not answer in time included. A caller's own time,
		// budget or place in line is its own.
		if p.Held && ctx.Err() == nil && errors.Is(err, ErrHeldUnavailable) &&
			!errors.Is(err, core.ErrForegroundOnly) && !errors.Is(err, core.ErrBudgetExhausted) {
			f.heldErr = err
			f.heldFailures.Add(1)
		}
		f.e.stats.errors.Add(1)
		return Payload{}, g, err
	}
	if current && recovery == nil && f.e.torBoxBackground(ctx, p.Provider) && p.URL != "" &&
		(out.Provider != p.Provider || urlHost(out.URL) != urlHost(p.URL)) &&
		(!f.e.recent.flows(out.Provider, urlHost(out.URL), f.e.now()) || f.e.torBoxHostPaused(out.Provider, out.URL)) {
		return p, g, core.ErrSourceUnavailable
	}
	f.e.stats.refreshes.Add(1)
	f.mu.Lock()
	if f.gen != g {
		p, g = f.pl, f.gen
		f.mu.Unlock()
		return p, g, nil
	}
	if !p.sameStreamEncoding(out) || out.streamSize() != f.size {
		f.mu.Unlock()
		if expired {
			f.expiryRetryAt = f.e.now().Add(expiryRelinkWindow)
			return Payload{}, g, fmt.Errorf("the renewed link served a different file size: %w", core.ErrSourceUnavailable)
		}
		return Payload{}, g, fmt.Errorf("debrid: %s changed size: %w", p.Name(), core.ErrArticleCorrupt)
	}
	moved := out.TorrentID != p.TorrentID || out.Provider != p.Provider
	f.pl = out
	if out.URL != p.URL && !out.directUnresolved {
		f.notifyAddonTargetLocked()
	}
	f.routeDegraded = false // a freshly minted link answers for its own route
	f.gen++
	g = f.gen
	hunt := f.endHuntLocked()
	f.mu.Unlock()
	if hunt != nil {
		hunt() // a hunt on the refreshed generation's behalf ended with it; parked probes die at once
	}
	if moved {
		f.e.kickLeases() // lease the torrent the file now streams from
	}
	return out, g, nil
}

// renewExpiredLink runs under linkGate so one file only has one active renewal.
func (f *remoteFile) renewExpiredLink(ctx context.Context, p Payload) (Payload, error) {
	if err := ctx.Err(); err != nil {
		return p, err
	}
	// Under linkGate: a matching shadow is one atomic add; a difference or an
	// unmarked Play reads the caller's frames at most once per key per hour,
	// and nothing waits.
	if p.OnDemand && !shadowed(ctx, lane.SiteOnDemandRenew, lane.OnDemand, lane.PluginProvider, core.OnDemandStreamsAllowed(ctx)) {
		return p, core.ErrForegroundOnly
	}
	now := f.e.now()
	torBox := f.torBoxMidPlay(p)
	if torBox {
		if err := f.waitTorBoxRenewal(ctx, p, now); err != nil {
			return p, err
		}
		now = f.e.now()
	} else if now.Before(f.expiryRetryAt) || now.Before(f.expiryAttempts[0].Add(expiryRelinkWindow)) {
		return p, fmt.Errorf("debrid: could not renew the expired link for %s: %w", p.Name(), core.ErrSourceUnavailable)
	}
	previousAttempts := f.expiryAttempts
	f.expiryAttempts[0], f.expiryAttempts[1] = f.expiryAttempts[1], now

	refreshCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	svc := f.e.svc
	var out Payload
	var err error
	if p.IsDirect() && (p.OnDemand || p.AddonStream != nil && p.AddonStream.IndexerID != "" || p.redirectedFromAddon()) {
		out, err = svc.refreshAddonStream(refreshCtx, p, p.redirectedFromAddon() && !f.hasMedia.Load())
	} else {
		out, err = svc.Refresh(refreshCtx, p, true)
	}
	// A background caller can be refused even when Play can renew the link.
	// Leave the shared retry allowance available for that viewer.
	if errors.Is(err, core.ErrForegroundOnly) {
		f.expiryAttempts = previousAttempts
		if torBox {
			f.mu.Lock()
			f.torBoxRenewals = max(0, f.torBoxRenewals-1)
			f.mu.Unlock()
		}
		return p, err
	}
	if err != nil && ctx.Err() == nil {
		// Concurrent reads must not each submit an add-on open or provider
		// request after a renewal has already failed.
		if torBox && !errors.Is(err, core.ErrOriginalLost) && !errors.Is(err, core.ErrArticleMissing) {
			f.torBoxHoldUntil = f.e.now().Add(torBoxRenewalHold)
			if retry := core.SourceRetryAt(err); retry.After(f.torBoxHoldUntil) {
				f.torBoxHoldUntil = retry
			}
			return p, torBoxLinkHold(f.torBoxHoldUntil, err)
		}
		f.expiryRetryAt = now.Add(expiryRelinkWindow)
		err = fmt.Errorf("debrid: could not renew the expired link for %s: %w: %w", p.Name(), core.ErrSourceUnavailable, sanitize(err))
	}
	return out, err
}

func (f *remoteFile) torBoxMidPlay(p Payload) bool {
	return p.Kind == config.DebridTorBox && !p.IsDirect() && !p.IsPluginProvider() && f.hasMedia.Load()
}

func torBoxLinkHold(until time.Time, cause error) error {
	return &core.SourceCooldownError{Account: "TorBox media", Until: until, Cause: cause}
}

// Only the shared renewal owner sleeps and spends an attempt.
func (f *remoteFile) waitTorBoxRenewal(ctx context.Context, p Payload, now time.Time) error {
	if now.Before(f.expiryRetryAt) {
		return fmt.Errorf("debrid: could not renew the expired link for %s: %w", p.Name(), core.ErrSourceUnavailable)
	}
	if now.Before(f.torBoxHoldUntil) {
		return torBoxLinkHold(f.torBoxHoldUntil, core.ErrSourceUnavailable)
	}
	f.mu.Lock()
	if f.torBoxRenewals >= 2 {
		if until := f.expiredAt.Add(torBoxRenewalHold); now.Before(until) {
			f.mu.Unlock()
			return torBoxLinkHold(until, core.ErrSourceUnavailable)
		}
		f.torBoxRenewals, f.torBoxEdgeTried = 0, false
	}
	due := f.expiredAt.Add(time.Duration(f.torBoxRenewals+1) * torBoxRenewalDelay)
	f.mu.Unlock()
	if wait := due.Sub(now); wait > 0 {
		if err := sleep(ctx, wait); err != nil {
			return err
		}
	}
	f.mu.Lock()
	f.torBoxRenewals++
	f.mu.Unlock()
	return nil
}

func (f *remoteFile) rejectMediaLink(ctx context.Context, p Payload, gen int, start int64) {
	if f.torBoxMidPlay(p) {
		if f.lockLink(ctx) != nil {
			return
		}
		defer func() { <-f.linkGate }()
		f.mu.Lock()
		probe := f.gen == gen && f.expiredGen != gen && f.torBoxRenewals > 0 && !f.torBoxEdgeTried
		if probe {
			f.torBoxEdgeTried = true
		}
		f.mu.Unlock()
		if probe && f.e.backoff != nil {
			probeCtx, cancel := context.WithTimeout(ctx, edgeProbeBudget)
			usable := func(url string) bool {
				return url != "" && dialAddr(url) != dialAddr(p.URL) && !f.e.backoff.down(urlHost(url))
			}
			moved, _ := f.rerouteWave(probeCtx, p.URL, usable, start, make(map[string]bool), false, 1)
			cancel()
			if moved {
				return
			}
		}
	}
	f.markLinkExpired(gen)
}

func (f *remoteFile) linkSnapshot() (Payload, int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pl, f.gen, f.expiredGen == f.gen
}

func (f *remoteFile) markLinkExpired(gen int) {
	f.mu.Lock()
	if f.gen == gen && f.expiredGen != gen {
		f.expiredGen = gen
		f.expiredAt = f.e.now()
	}
	f.mu.Unlock()
}

// moveFromHost changes provider without regenerating links on the blocked host.
func (f *remoteFile) moveFromHost(ctx context.Context, gen int) bool {
	if f.lockLink(ctx) != nil {
		return false
	}
	defer func() { <-f.linkGate }()
	p, current := f.payload()
	if current != gen {
		return true
	}
	if p.IsDirect() || p.IsPluginProvider() || p.isCompressedZip() || f.e.torBoxBackground(ctx, p.Provider) {
		return false
	}
	out, err := f.e.svc.alternateProvider(ctx, p)
	if err != nil || !p.sameStreamEncoding(out) || out.streamSize() != f.size {
		return false
	}
	f.mu.Lock()
	if f.gen != gen {
		f.mu.Unlock()
		return true
	}
	f.pl = out
	f.routeDegraded = false // another provider's route answers for itself
	f.gen++
	hunt := f.endHuntLocked()
	f.mu.Unlock()
	if hunt != nil {
		hunt() // the old provider's hunt has no work left on this provider's evidence
	}
	f.e.kickLeases()
	return true
}

// Rerouting a link whose CDN node stopped answering (issue #396).
const (
	rerouteLinks    = 3                // fresh links one wave asks for before trying another provider
	rerouteBudget   = 10 * time.Second // bounds one wave: API calls and the alternate provider
	rerouteSpacing  = 5 * time.Second  // between waves that found a live node
	rerouteCooldown = 20 * time.Second // after a wave that found none
	// routeDiscoveryWaves bounds the hunt for a flowing route after a
	// degraded adoption: each hunt wave is a normal probe wave (cap and
	// budget) that visits each candidate at most once, so exploration
	// per generation is bounded by cap × waves, never by the ledger.
	// Refresh and replay pacing bound how often a fresh hunt may start.
	routeDiscoveryWaves = 4
)

// reroute first tries the existing signed link on another approved edge.
// Replay and provider API refresh have independent budgets and pacing:
// an unresponsive API or a sticky routing answer must not suppress replay.
// Readers share one wave. A changed URL can be probed immediately, while
// identical failed probes and API waves remain bounded separately.
func (f *remoteFile) reroute(ctx context.Context, failed string, gen int, start int64) bool {
	return f.rerouteHost(ctx, failed, gen, start, false)
}

func (f *remoteFile) rerouteHost(ctx context.Context, failed string, gen int, start int64, dead bool) bool {
	if f.e.svc == nil || f.e.backoff == nil {
		return false
	}
	failedAddr := dialAddr(failed)
	usable := func(u string) bool {
		return u != "" && dialAddr(u) != failedAddr && !f.e.backoff.down(urlHost(u))
	}
	select {
	case f.rerouteSem <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	defer func() { <-f.rerouteSem }()
	if ctx.Err() != nil {
		return false
	}
	p, g := f.payload()
	background := f.e.torBoxBackground(ctx, p.Provider)
	if g != gen && usable(p.URL) && (!background ||
		f.e.recent.flows(p.Provider, urlHost(p.URL), f.e.now()) && !f.e.torBoxHostPaused(p.Provider, p.URL)) {
		return true
	}
	replay := func() bool {
		p, _ := f.payload()
		f.mu.Lock()
		replayKey := p.Provider + "|" + p.URL
		due := replayKey != f.replayURL || !f.e.now().Before(f.replayAt)
		if due {
			f.replayURL = replayKey
			f.replayAt = f.e.now().Add(rerouteSpacing)
		}
		f.mu.Unlock()
		if !due || ctx.Err() != nil {
			return false
		}
		rctx, cancel := context.WithTimeout(ctx, rerouteBudget)
		moved, replayed := f.rerouteWave(rctx, failed, usable, start, nil, dead, recentEdgeTries)
		cancel()
		if replayed {
			f.mu.Lock()
			f.replayURL = ""
			f.replayAt = time.Time{}
			f.mu.Unlock()
			np, _ := f.payload()
			f.e.log.Info("debrid media link replayed on an approved edge", "release", f.id,
				"failedHost", urlHost(failed), "host", urlHost(np.URL))
		}
		return moved
	}
	// This is deliberately above the API cooldown, with its own context.
	if replay() {
		return true
	}
	if background && !dead {
		return false
	}
	if p, _ := f.payload(); f.e.accountMediaRefusal(p.Provider) != nil {
		return false
	}
	f.mu.Lock()
	apiDue := !f.e.now().Before(f.rerouteAt)
	f.mu.Unlock()
	if !apiDue || ctx.Err() != nil {
		return false
	}
	wctx, cancel := context.WithTimeout(ctx, rerouteBudget)
	p, _ = f.payload()
	var recovery *deadHostRecovery
	if background {
		recovery = &deadHostRecovery{failed: failed, start: start}
	}
	moved := false
	for i := 1; i <= rerouteLinks && !moved; i++ {
		lp, g, err := f.linkWithRecovery(wctx, true, recovery, gen)
		if errors.Is(err, errDeadHostCandidate) {
			continue
		}
		if err != nil {
			f.e.log.Warn("debrid link refresh after media host failure failed", "release", f.id,
				"provider", p.Provider, "failedHost", urlHost(failed), "err", sanitize(err))
			break
		}
		gen = g
		u := lp.URL
		moved = usable(u) && (!background || f.e.recent.flows(lp.Provider, urlHost(u), f.e.now()))
		f.e.log.Info("debrid link refreshed after media host failure", "release", f.id, "provider", p.Provider,
			"failedHost", urlHost(failed), "host", urlHost(u), "attempt", i, "newHost", moved)
	}
	if !moved && wctx.Err() == nil && f.moveFromHost(wctx, gen) {
		np, _ := f.payload()
		if moved = usable(np.URL); moved {
			f.e.log.Info("debrid release moved off a failed media host", "release", f.id,
				"failedHost", urlHost(failed), "provider", np.Provider, "host", urlHost(np.URL))
		}
	}
	cancel()
	// A refresh may have supplied a new token on the same pinned host.
	// Probe it with the replay budget, never with the exhausted API budget.
	if !moved {
		moved = replay()
	}
	wait := rerouteSpacing
	if !moved {
		wait = rerouteCooldown
		f.e.log.Warn("debrid media host failed and no other route was found", "release", f.id,
			"provider", p.Provider, "host", urlHost(failed), "retryAfter", wait)
	}
	f.mu.Lock()
	f.rerouteAt = f.e.now().Add(wait)
	f.mu.Unlock()
	return moved
}

// kickDiscovery starts one bounded hunt for a flowing route if the file
// rides a degraded one and no hunt is already in flight. Delivered blocks
// are the metronome because a slow-but-answering route never trips the
// zero-byte stall detector: without this, a healthy edge behind a fully
// dribbled set would stay unfound while the degraded route kept playing.
// The kick never queues: it claims the shared reroute slot before starting
// the worker. It returns the completion channel only if it starts a wave.
func (f *remoteFile) kickDiscovery(owner context.Context) <-chan struct{} {
	if owner == nil {
		owner = f.ctx
	}
	f.mu.Lock()
	now := f.e.now()
	if owner.Err() != nil || f.ctx.Err() != nil || f.closed || !f.routeDegraded || f.discoverLeft <= 0 || f.discovering || now.Before(f.replayAt) {
		f.mu.Unlock()
		return nil
	}
	select {
	case f.rerouteSem <- struct{}{}:
	default:
		f.mu.Unlock()
		return nil
	}
	f.discovering = true
	// An exploration is cancellable at the next lifecycle transition: stream
	// close and adopt end the old hunt actively, not merely its adoption.
	hctx, cancel := context.WithCancel(owner)
	f.huntCancel = cancel
	seq := f.huntSeq
	f.huntSeq++
	baseGen := f.gen // the degraded generation this hunt serves; the replacement payload is not its business
	f.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.discoverStrictRoute(hctx, cancel, seq, baseGen)
	}()
	return done
}

type edgeDiscoveryKey struct{}

// discoverStrictRoute probes for a route that FLOWS, away from the
// delivery path: block reads never wait on it. The flight is one probe
// wave using the replay wave's cap, budget and shared semaphore. Retiring
// the source, closing the engine or reaching the wave's deadline ends the
// wave. Adoption uses the same snapshot re-check as replay. Only an approved
// candidate is adopted here: a hunt that dribbles settles the degraded
// route one wave poorer, and after routeDiscoveryWaves such waves the
// degradation settles until some real failure reroutes the file.
func (f *remoteFile) discoverStrictRoute(hctx context.Context, cancel context.CancelFunc, seq int64, baseGen int) {
	defer cancel()
	defer func() {
		f.mu.Lock()
		<-f.rerouteSem
		f.discovering = false
		if seq == f.huntSeq-1 {
			f.huntCancel = nil // only the newest flight may retire the handle
		}
		f.mu.Unlock()
	}()
	f.mu.Lock()
	now := f.e.now()
	if hctx.Err() != nil || f.closed || f.gen != baseGen || now.Before(f.replayAt) {
		f.mu.Unlock()
		return
	}
	// Pace actual waves with replay. A wave cancelled before it reaches
	// this point leaves the next delivery eligible.
	f.replayAt = now.Add(rerouteSpacing)
	visit, from := f.freshVisit(), f.degradedFrom
	f.mu.Unlock()
	wctx, waveCancel := context.WithTimeout(context.WithValue(hctx, edgeDiscoveryKey{}, true), rerouteBudget)
	defer waveCancel()
	p, _ := f.payload()
	failed := from
	if failed == "" {
		failed = p.URL
	}
	failedAddr := dialAddr(failed)
	usable := func(u string) bool {
		return u != "" && dialAddr(u) != failedAddr && !f.e.backoff.down(urlHost(u))
	}
	moved, replayed := f.rerouteWave(wctx, failed, usable, 0, visit, false, recentEdgeTries)
	if replayed {
		return // promoted on flow proof; the degraded state ended in the wave
	}
	if moved { // another route won under us and owns the file's evidence now
		return
	}
	f.mu.Lock()
	// Last close cancels under this lock. Even if a new stream has
	// reopened the file, a wave from the old stream cannot spend budget.
	if hctx.Err() == nil && f.routeDegraded && f.gen == baseGen {
		f.discoverLeft--
	}
	f.mu.Unlock()
}

func (f *remoteFile) blockLen(idx int64) int64 {
	if idx == f.nblocks-1 {
		return f.size - idx*f.e.block
	}
	return f.e.block
}

func (f *remoteFile) memGetLocked(idx int64) []byte {
	if w := f.writing[idx]; w != nil {
		return w.data
	}
	if data := f.edges[idx]; data != nil {
		return data
	}
	if data, ok := f.mem.Get(idx); ok {
		return data
	}
	if f.text != nil {
		if data, ok := f.text.Get(idx); ok {
			return data
		}
	}
	if data := f.cacheBlock(idx); data != nil {
		return data
	}
	return f.historyBlock(idx)
}

func (f *remoteFile) memoryKey(idx int64) ramcache.Key {
	return ramcache.Key{Kind: ramcache.Debrid, ID: f.id, Tag: f.tag, Index: idx}
}

func (f *remoteFile) cacheBlock(idx int64) []byte {
	data, _ := f.e.memoryCache.Get(f.memoryKey(idx)).([]byte)
	return data
}

func (f *remoteFile) pinnedBlock(idx int64) bool {
	start := idx * f.e.block
	return start < pinnedHeadBytes || start >= max(pinnedHeadBytes, f.size-pinnedTailBytes)
}

// sideReadTarget reports whether a disjoint bounded read without an explicit
// DirectSeekRead length targets the container head or EOF index window from a
// playhead outside that window. Keeping the tail window tighter than
// pinnedTailBytes ensures late-file seeks on smaller files still cancel the
// old epoch normally.
func (f *remoteFile) sideReadTarget(first, lastBlock, playhead int64) bool {
	if f.size <= pinnedHeadBytes+sideReadTailBytes {
		return false
	}
	firstOff := first * f.e.block
	lastOff := lastBlock * f.e.block
	playheadOff := playhead * f.e.block
	tailStart := f.size - sideReadTailBytes
	if lastOff < pinnedHeadBytes {
		return playheadOff >= pinnedHeadBytes
	}
	if firstOff >= tailStart {
		return playheadOff < tailStart
	}
	return false
}

func (f *remoteFile) memPutLocked(idx int64, data []byte) {
	// Cache only completed blocks. Failed/cancelled flights never publish here.
	// The remoteFile key and tag bind these bytes to one release and file.
	if f.memoryIdle {
		return
	}
	f.e.memoryCache.Put(f.memoryKey(idx), data, int64(cap(data)))
	if f.pinnedBlock(idx) {
		if f.edges == nil {
			f.edges = make(map[int64][]byte)
		}
		f.edgeBytes += int64(cap(data) - cap(f.edges[idx]))
		f.edges[idx] = data
	} else {
		f.mem.Add(idx, data)
	}
	f.trimMemoryLocked(f.e.fileMemoryBudget())
}

func (f *remoteFile) dropMemory() {
	f.bmu.Lock()
	f.mem.Clear()
	f.text = nil
	f.edges = nil
	f.edgeBytes = 0
	f.bmu.Unlock()
}

// inMemoryLocked reports a block that is in memory or on its way.
func (f *remoteFile) inMemoryLocked(idx int64) bool {
	return f.storedInMemoryLocked(idx) || f.flights[idx] != nil
}

func (f *remoteFile) storedInMemoryLocked(idx int64) bool {
	return f.writing[idx] != nil || f.edges[idx] != nil || f.mem.Contains(idx) || f.text != nil && f.text.Contains(idx) || f.cacheBlock(idx) != nil || f.historyBlock(idx) != nil
}

// segment is the number of block idx in the segment cache. Whatever asks the cache
// for a block of this file, or stores one, goes by it.
func (f *remoteFile) segment(idx int64) int { return core.PartSegment(f.part, idx) }

// onDisk reports a block the segment cache still holds. The cache evicts on
// its own, so a block stored earlier may be gone: ask it when it can say. That
// can read the disk, so callers must not hold bmu: every read of the file
// needs it.
func (f *remoteFile) onDisk(idx int64) bool {
	if h, ok := f.e.cache.(core.SegmentPresence); ok {
		return h.Has(f.id, f.segment(idx))
	}
	f.bmu.Lock()
	defer f.bmu.Unlock()
	return f.stored[idx]
}

// lookup reports whether a block is here or on its way, and its flight.
func (f *remoteFile) lookup(idx int64) (bool, *blockFlight) {
	f.bmu.Lock()
	have, fl := f.inMemoryLocked(idx), f.flights[idx]
	f.bmu.Unlock()
	return have || f.onDisk(idx), fl
}

func (f *remoteFile) present(idx int64) bool {
	have, _ := f.lookup(idx)
	return have
}

// ownBlocksKey carries the ownBlocks of an open film to what it asks for.
type ownBlocksKey struct{}

// ownBlocks has a bit for each piece that an open film has asked for or read itself.
type ownBlocks struct {
	mu   sync.Mutex
	bits []uint64
}

func (b *ownBlocks) add(from, to int64) {
	if b == nil || from >= to {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if missing := (to-1)/64 + 1 - int64(len(b.bits)); missing > 0 {
		b.bits = append(b.bits, make([]uint64, missing)...)
	}
	for i := from; i < to; i++ {
		b.bits[i/64] |= 1 << (i % 64)
	}
}

func (b *ownBlocks) has(i int64) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return i >= 0 && i/64 < int64(len(b.bits)) && b.bits[i/64]&(1<<(i%64)) != 0
}

// joined reports whether a read at block first goes on from what is being read. That is
// so for a piece that this open film has asked for itself, or that follows one it has
// read: its sound can lie far from its picture, so it is read at two places in turn. A
// piece that only lay there, from an earlier visit or a preview picture, says nothing: a
// jump to it is reading on when it lies beside the newest read, last, or when everything
// between them is here.
func (s *httpSource) joined(last, first int64) bool {
	f := s.f
	if last < 0 || !f.present(first) {
		return false
	}
	if s.own.has(first) || s.own.has(first-1) {
		return true
	}
	step, away := int64(1), first-last
	if away < 0 {
		step, away = -1, -away
	}
	if away <= freshRunBlocks {
		return true
	}
	if away > maxReadAheadBytes*defaultHostConnections/f.e.block {
		return false
	}
	for i := first - step; i != last; i -= step {
		if !f.present(i) {
			return false
		}
	}
	return true
}

func (f *remoteFile) diskGet(ctx context.Context, idx int64) ([]byte, bool) {
	if f.e.cache == nil {
		return nil, false
	}
	raw, ok := core.GetCachedSegment(ctx, f.e.cache, f.id, f.segment(idx))
	if ctx.Err() != nil {
		return nil, false
	}
	if !ok || int64(len(raw)) != 8+f.blockLen(idx) || !bytes.Equal(raw[:8], f.tag[:]) {
		// Evicted, or another file's block: not present for this file.
		f.bmu.Lock()
		delete(f.stored, idx)
		f.bmu.Unlock()
		return nil, false
	}
	return raw[8:], true
}

// segmentPeeker is the segment cache's cheap presence check
// (segcache.Cache.Peek): header and payload prefix only.
type segmentPeeker interface {
	Peek(releaseID string, segment, n int) ([]byte, int64, bool)
}

// diskHas reports whether this file's block idx is on disk, checking its
// size and file tag without reading the block. Preload verification uses
// it; diskGet read and checksummed every shelved block on each pass.
func (f *remoteFile) diskHas(ctx context.Context, idx int64) bool {
	if f.e.cache == nil {
		return false
	}
	p, ok := f.e.cache.(segmentPeeker)
	if !ok {
		_, ok = f.diskGet(ctx, idx)
		return ok
	}
	prefix, size, ok := p.Peek(f.id, f.segment(idx), 8)
	if !ok || size != 8+f.blockLen(idx) || !bytes.Equal(prefix, f.tag[:]) {
		f.bmu.Lock()
		delete(f.stored, idx)
		f.bmu.Unlock()
		return false
	}
	return true
}

func (f *remoteFile) store(idx int64, data []byte) {
	var err error
	if pw, ok := f.e.cache.(core.SegmentPartsWriter); ok {
		// The cache writes the tag and the block as they are: no joined
		// copy of each block just to prepend eight bytes.
		err = pw.PutParts(f.id, f.segment(idx), f.tag[:], data)
	} else {
		buf := make([]byte, 8+len(data))
		copy(buf, f.tag[:])
		copy(buf[8:], data)
		err = f.e.cache.Put(f.id, f.segment(idx), buf)
	}
	if err == nil {
		f.bmu.Lock()
		// Keep successful writes marked without retaining one entry per
		// block for caches that already answer presence queries.
		if _, hasPresence := f.e.cache.(core.SegmentPresence); hasPresence && len(f.stored) >= recentStoredBlocks {
			clear(f.stored)
		}
		f.stored[idx] = true
		f.bmu.Unlock()
	}
}

// block returns one block, fetching a run of up to runBlocks starting at
// it when it is neither in memory, on disk nor in flight. runCtx scopes a
// read-ahead run (nil = the file's lifetime).
func (f *remoteFile) block(ctx context.Context, idx int64, mode fetchMode, runBlocks int64, runCtx context.Context, initial *blockFlight) ([]byte, error) {
	if idx < 0 || idx >= f.nblocks {
		return nil, io.EOF
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(readAtDefaultBudget)
	}
	var prefix []byte
	lanesFailed, told, askedItself := 0, false, false
	for attempt := 0; attempt < 3; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		refused := mode == fetchUrgent && f.isRateLimited()
		f.bmu.Lock()
		if d := f.memGetLocked(idx); d != nil {
			f.bmu.Unlock()
			f.e.stats.memHits.Add(1)
			return d, nil
		}
		current := f.flights[idx]
		fl := current
		if initial != nil {
			// A foreground flight can finish and retire before read-ahead
			// returns. Observe its result instead of starting a second run.
			fl, initial = initial, nil
		}
		// A lane may still wait for its answer while the reserve brings the
		// block, or has brought it. The reader takes what comes first.
		var kept *blockFlight
		var ask *directLane
		mayBeStored, keep := false, false
		if fl != nil && fl != current {
			select {
			case <-fl.done:
			default:
				if current != nil && current.lane == fl {
					kept = current
				} else if current == nil {
					mayBeStored = true
				}
			}
		}
		if refused && fl != nil && fl == current && fl.reserve != nil && fl.behind(idx) {
			arrival := f.reserveArrivalLocked(fl.reserve, idx)
			f.bmu.Unlock()
			if wait := f.reserveWait(arrival); wait > maxDemandMediaPause || wait >= time.Until(deadline) {
				return nil, mediaPausedError(mediaPause{until: f.e.now().Add(wait), status: http.StatusTooManyRequests}, f.e.now())
			} else if wait > 0 {
				if err := sleep(ctx, wait); err != nil {
					return nil, err
				}
				attempt++
				continue
			}
			f.bmu.Lock()
			if f.flights[idx] != fl {
				f.bmu.Unlock()
				continue
			}
			keep = true
			if arrival > tellReserveWait && !told {
				told = true
				defer core.SourceWaits(ctx)()
			}
		}
		if fl != nil && fl == current && mode == fetchUrgent && !keep && fl.reserve != nil && fl.behind(idx) {
			// The reserve goes on until the server has accepted the player's
			// own request. If it refuses that one, the reserve still comes.
			switch {
			case current.lane != nil:
				kept, fl = current, current.lane
			case lanesFailed > 0 && f.reserveArrivalLocked(fl.reserve, idx) <= reserveReach:
				// It comes sooner than another try would.
			case f.reservedLocked(idx):
				kept, fl = current, nil
				ask = f.newLaneLocked(newJumpGroup(), idx)
			}
		}
		if fl != nil && fl == current && mode == fetchUrgent && fl.mode == fetchPrefetch && !keep &&
			fl.stopBatch != nil && fl.reserve == nil && fl.behind(idx) && callerUrgent(ctx) {
			f.retireBatchLocked(fl)
			fl = nil
		}
		if fl != nil && fl == current && mode == fetchUrgent && fl.mode == fetchPrefetch && !keep && fl.reserve == nil && fl.stopBatch == nil && fl.behind(idx) && !fl.tailPrefetch && fl.encoderWarm == nil {
			// // A prefetch run started earlier in the file has
			// claimed this block but has not reached it. Waiting would
			// fill sequentially up to the offset. Steal this block and
			// the unread tail so the urgent GET can cover a full window.
			select {
			case <-fl.done:
			default:
				runFirst := fl.first
				for i := idx; i < f.nblocks; i++ {
					of := f.flights[i]
					if of == nil || of.first != runFirst || of.mode == fetchUrgent {
						break
					}
					f.unclaimLocked(i)
				}
				fl = nil
			}
		}
		f.bmu.Unlock()
		if fl == nil || mayBeStored && f.onDisk(idx) {
			if d, ok := f.diskGet(ctx, idx); ok {
				f.e.stats.diskHits.Add(1)
				if mode != fetchPrefetch {
					f.bmu.Lock()
					f.memPutLocked(idx, d)
					f.bmu.Unlock()
				}
				return d, nil
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if fl == nil {
			if runCtx == nil {
				if core.IsUnattendedMedia(ctx) || isAnalysisRead(ctx) || mode == fetchPrefetch || mode == fetchMetadata {
					runCtx = ctx
				} else {
					runCtx = f.ctx
				}
			}
			run := inheritReadPriority(runCtx, ctx)
			if len(prefix) > 0 {
				run = context.WithValue(run, resumedWarmPrefixKey{}, prefix)
			}
			if ask != nil {
				run = context.WithValue(run, directLaneKey{}, ask)
			}
			fl, _ = f.startRun(withAccountSample(run, ctx), idx, runBlocks, mode, false)
		}
		if fl.demand != nil && callerUrgent(ctx) && (mode == fetchUrgent || core.IsAwaitedText(ctx) || (mode == fetchMetadata && (fl.tailPrefetch || fl.encoderWarm != nil))) {
			f.promoteDemand(fl)
		}
		stopWarmWait := func() {}
		if callerUrgent(ctx) && (mode == fetchUrgent || mode == fetchMetadata) {
			if fl.encoderWarm != nil {
				stopWarmWait = fl.encoderWarm.watch(fl.done)
			} else if fl.stopWarm != nil && mode == fetchUrgent {
				timer := time.AfterFunc(warmDemandWait, fl.stopWarm)
				stopWarmWait = func() { timer.Stop() }
			}
		}
		stopWatching := fl.transfer.Watch(ctx)
		if kept != nil {
			stopLane, stopKept := stopWatching, kept.transfer.Watch(ctx)
			stopWatching = func() { stopLane(); stopKept() }
			select {
			case <-kept.done:
			case <-fl.done:
			case <-ctx.Done():
			}
			select {
			case <-kept.done:
				if kept.err == nil {
					stopWatching()
					stopWarmWait()
					return kept.data, nil
				}
			default:
			}
		}
		select {
		case <-fl.done:
			stopWatching()
		case <-ctx.Done():
			stopWatching()
			stopWarmWait()
			if mode != fetchDurable {
				return nil, ctx.Err()
			}
			select {
			case <-fl.done:
				// Honor a result that settled as the deadline expired.
			default:
				if fl.received.Load() {
					return fl.data, nil
				}
				return nil, ctx.Err()
			}
		}
		stopWarmWait()
		if fl.err == nil {
			if read, _ := ctx.Value(capResponseKey{}).(*capResponseRead); read != nil {
				read.measurement.FirstUpstream(fl.capWait.since(read.began))
			}
			return fl.data, nil
		}
		if fl.unattended && !core.IsUnattendedMedia(ctx) &&
			(errors.Is(fl.err, ErrRateLimited) || errors.Is(fl.err, core.ErrDebridThrottled)) {
			continue // the throttled flight retired before publishing its error
		}
		if !askedItself && mayAskItself(ctx, mode, fl.err) {
			askedItself = true
			continue
		}
		if fl.moved && (mode != fetchPrefetch || !core.HasWarmReadWindow(ctx)) {
			// Whoever waits for a block that comes another way asks again. Only
			// a reserve looks first where the player is now.
			if fl.laneErr != nil && !errors.Is(fl.laneErr, errRunCancelled) && !f.isRateLimited() {
				if lanesFailed++; lanesFailed > 1 {
					return nil, fl.laneErr
				}
			}
			continue
		}
		if !errors.Is(fl.err, errRunCancelled) {
			if (mode == fetchUrgent || mode == fetchMetadata) && callerUrgent(ctx) {
				payload, _ := f.payload()
				f.e.mediaThrottleImpact(ctx, payload.Provider, fl.err)
			}
			until, refused := mediaRefusedUntil(fl.err)
			if (mode != fetchUrgent && mode != fetchMetadata) || !callerUrgent(ctx) || !refused {
				return nil, fl.err
			}
			// A demand reader (playhead or foreground probe) can join a flight
			// that fails on a short pause. Wait after the flight retires so it
			// releases its slots and each reader can use its own deadline.
			// Longer pauses still reach source failover promptly.
			wait := max(0, until.Sub(f.e.now()))
			if wait > maxDemandMediaPause || wait >= time.Until(deadline) {
				return nil, fl.err
			}
			if err := sleep(ctx, wait); err != nil {
				return nil, err
			}
			attempt++
			continue
		}
		attempt++
		if runCtx != nil && runCtx.Err() != nil {
			return nil, runCtx.Err()
		}
		if mode != fetchUrgent && mode != fetchMetadata {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, errRunCancelled
		}
		if len(fl.prefix) > len(prefix) {
			prefix = fl.prefix
		}
	}
	return nil, fmt.Errorf("debrid: block %d: %w", idx, core.ErrSourceUnavailable)
}

// startRun registers flights for a run of missing blocks starting at idx
// and fetches them with one range request. It returns idx's flight and
// whether this call started the run. slotHeld means the caller already
// holds a read-ahead slot for the run (released when it ends).
func (f *remoteFile) startRun(ctx context.Context, idx, n int64, mode fetchMode, slotHeld bool) (*blockFlight, bool) {
	return f.startRunRecording(ctx, idx, n, mode, slotHeld, nil)
}

func (f *remoteFile) startRunRecording(ctx context.Context, idx, n int64, mode fetchMode, slotHeld bool, record map[int64]*blockFlight) (*blockFlight, bool) {
	lane, _ := ctx.Value(directLaneKey{}).(*directLane)
	// A lane may take a block that a reserve holds and has not reached.
	takesLocked := func(i int64) bool { return lane != nil && f.reservedLocked(i) }
	flying := func() *blockFlight {
		fl := f.flights[idx]
		if fl == nil || takesLocked(idx) {
			return nil
		}
		if record != nil {
			record[idx] = fl
		}
		return fl
	}
	held := func(i int64) bool {
		f.bmu.Lock()
		have := f.inMemoryLocked(i) && !takesLocked(i)
		f.bmu.Unlock()
		return have || f.onDisk(i)
	}
	f.bmu.Lock()
	fl := flying()
	f.bmu.Unlock()
	if fl != nil {
		return fl, false
	}
	// Ask the disk before taking the lock again. The run ends at the first
	// block that is already here.
	minimum, _ := ctx.Value(refillBatchKey{}).(int64)
	skipHeld := slotHeld || record != nil
	if skipHeld && f.onDisk(idx) {
		return nil, false
	}
	end := min(idx+max(n, 1), f.nblocks)
	for i := idx + 1; i < max(end, min(idx+minimum, f.nblocks)); i++ {
		if held(i) {
			end = i
			break
		}
	}
	f.bmu.Lock()
	if fl := flying(); fl != nil {
		f.bmu.Unlock()
		return fl, false
	}
	if skipHeld && f.inMemoryLocked(idx) && !takesLocked(idx) {
		f.bmu.Unlock()
		return nil, false
	}
	runs, _ := ctx.Value(seekRunsKey{}).(*seekRuns)
	own, _ := ctx.Value(ownBlocksKey{}).(*ownBlocks)
	if !runs.register() {
		f.bmu.Unlock()
		fl := &blockFlight{done: make(chan struct{}), err: errRunCancelled}
		close(fl.done)
		return fl, false
	}
	var stopBatch context.CancelFunc
	if minimum > 0 {
		ctx, stopBatch = context.WithCancel(ctx)
	}
	var fls []*blockFlight
	demand := new(atomic.Bool)
	capWait := new(capWaitRecord)
	transfer := new(core.SourceTransfer)
	ctx = core.WithSourceProgress(ctx, &core.SourceProgress{Received: transfer.Receive})
	var stopWarm context.CancelFunc
	var encoderWarm *warmTransfer
	var reserve *reserveRun
	if mode == fetchPrefetch && core.SourceReadOrigin(ctx).Component == "playback.reserve" {
		reserve = newReserveRun(idx)
	}
	if mode == fetchPrefetch && core.IsEncoderWarm(ctx) {
		warmCtx, stop := context.WithCancel(ctx)
		encoderWarm = &warmTransfer{ctx: warmCtx, stop: stop, started: time.Now()}
	} else if mode == fetchPrefetch && reserve == nil && (core.HasWarmReadWindow(ctx) || core.IsSubtitleRead(ctx)) {
		ctx, stopWarm = context.WithCancel(ctx)
	}
	tailPrefetch := mode == fetchPrefetch && isTailPrefetch(ctx)
	unattended := core.IsUnattendedMedia(ctx)
	for i := idx; i < end; i++ {
		reserved := takesLocked(i)
		if i > idx && f.inMemoryLocked(i) && !reserved {
			break
		}
		fl := &blockFlight{transfer: transfer, done: make(chan struct{}), mode: mode, first: idx, reserve: reserve, demand: demand, capWait: capWait, stopWarm: stopWarm, stopBatch: stopBatch, encoderWarm: encoderWarm, tailPrefetch: tailPrefetch, unattended: unattended}
		if reserved {
			f.flights[i].lane = fl // the reserve keeps the block until this request is answered
		} else {
			f.flights[i] = fl
		}
		fls = append(fls, fl)
		if record != nil {
			record[i] = fl
		}
	}
	if stopBatch != nil {
		for _, fl := range fls {
			fl.end = idx + int64(len(fls))
		}
	}
	if reserve != nil {
		reserve.fls = fls
	} else if record != nil && lane == nil && mode == fetchUrgent {
		run := newReserveRun(idx)
		run.direct, run.fls = true, fls
		for _, fl := range fls {
			fl.run = run
		}
	}
	if lane != nil {
		lane.first, lane.end = idx, idx+int64(len(fls))
	}
	own.add(idx, idx+int64(len(fls)))
	f.runCount++
	f.bmu.Unlock()
	head := fls[0] // fetchRun drops published flights from fls
	go func() {
		if stopBatch != nil {
			defer stopBatch()
		}
		if stopWarm != nil {
			defer stopWarm()
		}
		if encoderWarm != nil {
			defer encoderWarm.stop()
		}
		if done, _ := ctx.Value(runDoneKey{}).(context.CancelFunc); done != nil {
			defer done()
		}
		if source, _ := ctx.Value(runSourceKey{}).(context.Context); source != nil {
			var stop context.CancelFunc
			ctx, stop = context.WithCancel(ctx)
			defer stop()
			defer context.AfterFunc(source, stop)()
			if source.Err() != nil {
				stop()
			}
		}
		defer runs.finish()
		defer func() {
			f.bmu.Lock()
			f.runCount--
			f.bmu.Unlock()
		}()
		f.fetchRun(ctx, idx, fls, mode, slotHeld)
	}()
	return head, true
}

// retireBatchLocked cancels the producer and unclaims only its own blocks.
func (f *remoteFile) retireBatchLocked(fl *blockFlight) {
	fl.stopBatch()
	for i := fl.first; i < fl.end; i++ {
		if old := f.flights[i]; old != nil && old.demand == fl.demand {
			f.unclaimLocked(i)
		}
	}
}

// connectionWanted reports requests that wait for a connection to this file's host.
func (f *remoteFile) connectionWanted() bool {
	p, _ := f.payload()
	return f.e.gate.wanted(dialAddr(p.URL))
}

// preemptWarm runs before file admission waits. Ordinary warm workers leave
// a slot free, but an existing sustain run can already occupy that slot.
func (f *remoteFile) preemptWarm() <-chan struct{} {
	f.bmu.Lock()
	defer f.bmu.Unlock()
	for _, admission := range f.warmRuns {
		if admission.ctx.Err() != nil {
			return admission.released // its connection is already being returned
		}
	}
	for _, admission := range f.warmRuns {
		if !admission.demand.Load() {
			admission.preempt() // retire the whole request, not just the wire read
			return admission.released
		}
	}
	return nil
}

func (f *remoteFile) promoteDemand(fl *blockFlight) {
	if fl.unattended {
		return
	}
	if fl.demand.CompareAndSwap(false, true) {
		f.e.limit.wake()
		budget := f.e.providerMedia
		if budget != nil && budget.requestWaiters.Load() > 0 {
			budget.mu.Lock()
			budget.signalLocked()
			budget.mu.Unlock()
		}
	}
}

func (f *remoteFile) finish(ctx context.Context, idx int64, fl *blockFlight, mode fetchMode) {
	f.bmu.Lock()
	if mode != fetchPrefetch || fl.encoderWarm != nil {
		f.memPutLocked(idx, fl.data)
	}
	if f.flights[idx] == fl {
		delete(f.flights, idx)
	} else {
		f.withdrawLaneLocked(idx, fl)
	}
	f.bmu.Unlock()
	if !fl.unattended {
		owner, _ := ctx.Value(runSourceKey{}).(context.Context)
		f.kickDiscovery(owner) // a delivered block is the only metronome a degraded route has
	}
	close(fl.done)
}

// fetchRun reads blocks [first, first+len(fls)) with one range request,
// publishing each block as soon as its bytes arrive. It drops each
// published flight from fls, so a long run does not keep its blocks alive.
func (f *remoteFile) fetchRun(ctx context.Context, first int64, fls []*blockFlight, mode fetchMode, slotHeld bool) {
	runCtx := ctx
	batched := fls[0].stopBatch != nil
	warm := fls[0].encoderWarm
	ctx = context.WithValue(ctx, capWaitKey{}, fls[0].capWait)
	ctx = context.WithValue(ctx, fetchModeKey{}, mode)
	ctx = context.WithValue(ctx, playheadDemandKey{}, fls[0].demand)
	var stopCallerWatch func() bool
	if caller, _ := ctx.Value(pluginReadCallerKey{}).(context.Context); caller != nil {
		// The epoch owns the range, but the caller can abandon a cold
		// read before it gets a block. Keep the tail shareable after that.
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		stopCallerWatch = context.AfterFunc(caller, cancel)
		defer stopCallerWatch()
		if caller.Err() != nil {
			cancel()
		}
	}
	// Only non-warm background responses may drain a short remainder.
	// Startup warming keeps ahead GETs through seek-wide cancellation, but
	// its window and host-slot preemption cancel obsolete GETs immediately.
	// Optional warm-window geometry is needed only for an active warm read.
	// Cancelled runs must retire their flights without touching source I/O.
	if mode == fetchPrefetch && core.HasWarmReadWindow(ctx) && ctx.Err() == nil {
		var retire context.CancelFunc
		ctx, retire = core.WarmReadContext(ctx, min((first+int64(len(fls)))*f.e.block, f.size))
		defer retire()
	}
	var preempt context.CancelFunc
	if mode == fetchReadAhead || mode == fetchPrefetch {
		var stop context.CancelFunc
		ctx, stop = context.WithCancel(ctx)
		defer stop()
		preempt = stop
	}
	reqCtx, httpCtx := ctx, ctx
	var remaining atomic.Int64
	remaining.Store(-1)
	if !batched && !core.IsUnattendedMedia(ctx) && (mode == fetchUrgent || ((mode == fetchReadAhead || mode == fetchPrefetch) && warm == nil && !core.HasWarmReadWindow(ctx) && !core.IsWarmExtras(ctx) && !core.IsSubtitleRead(ctx) && !isTailPrefetch(ctx))) {
		var cancelHTTP context.CancelFunc
		if mode != fetchUrgent && !core.IsAwaitedText(ctx) {
			var stop context.CancelFunc
			reqCtx, stop = f.yieldCtx(ctx)
			defer stop()
		}
		httpCtx, cancelHTTP = context.WithCancel(context.WithoutCancel(ctx))
		if owner, _ := ctx.Value(runSourceKey{}).(context.Context); owner != nil {
			// A short drain can survive a seek, but never its source.
			defer context.AfterFunc(owner, cancelHTTP)()
			if owner.Err() != nil {
				cancelHTTP()
			}
		}
		if preempt != nil {
			stopRun := preempt
			preempt = func() { stopRun(); cancelHTTP() }
		}
		finished := make(chan struct{})
		defer cancelHTTP()
		defer close(finished)
		go f.keepWarmOnYield(reqCtx, finished, &remaining, mode, cancelHTTP)
	}
	if batched && mode == fetchReadAhead {
		var stop context.CancelFunc
		reqCtx, stop = f.yieldCtx(ctx)
		defer stop()
		httpCtx = reqCtx
	}
	if preempt != nil {
		httpCtx = context.WithValue(httpCtx, fetchPreemptKey{}, preempt)
	}
	abandoned := func() bool {
		// The warm and request contexts are siblings. Owner cancellation
		// can reach the warm child first, while reqCtx still appears live.
		// A stall cancels only the warm child and promotes the same run.
		return reqCtx.Err() != nil || warm != nil &&
			(runCtx.Err() != nil || (warm.ctx.Err() != nil && !warm.stalled.Load()))
	}
	i := 0
	reserve := cmp.Or(fls[0].reserve, fls[0].run)
	lane, _ := ctx.Value(directLaneKey{}).(*directLane)
	fail := func(err error) {
		if core.IsSubtitleRead(ctx) {
			// A playhead may have joined this speculative flight. Let it
			// run an independent request before treating this as a failure.
			err = errors.Join(errRunCancelled, err)
		}
		if abandoned() {
			err = errRunCancelled // the run was abandoned; waiters fetch again
		}
		// Retire the entire failed tail before waking any reader. A caller
		// can immediately retry its first block; publishing failures one
		// block at a time lets that retry join later stale flights.
		f.bmu.Lock()
		if reserve != nil {
			f.endReserveLocked(reserve, first+int64(i), err, false)
			i = len(fls)
		}
		if lane != nil {
			lane.answeredLocked(f, false)
		}
		for j := i; j < len(fls); j++ {
			idx := first + int64(j)
			if f.flights[idx] == fls[j] {
				delete(f.flights, idx)
			}
			if lane != nil {
				// The reserve brings this block, has brought it, or ended for
				// this request. A failure here must not reach the player: he
				// takes the reserve's block or asks for his own.
				f.withdrawLaneLocked(idx, fls[j])
				fls[j].moved = true
			}
		}
		f.bmu.Unlock()
		for ; i < len(fls); i++ {
			fls[i].err = err
			if fls[i].moved {
				fls[i].laneErr, fls[i].err = err, errRunCancelled
			}
			close(fls[i].done)
		}
	}
	var slotGiven bool // a read-ahead follow-on took this run's slot
	if slotHeld {
		slot := f.raSlots
		if extra, _ := ctx.Value(sustainSlotKey{}).(bool); extra {
			slot = f.sustainSlot
		}
		defer func() {
			if !slotGiven {
				<-slot
			}
		}()
	}
	if abandoned() || !lane.mayAsk(reqCtx) {
		fail(errRunCancelled)
		return
	}
	// A planned warm occupies the same speculative slots as read-ahead,
	// leaving the next per-file connection available to urgent reads.
	if !slotHeld && !core.IsAwaitedText(ctx) && (mode == fetchReadAhead || mode == fetchPrefetch || (mode == fetchMetadata && !gateUrgent(ctx))) {
		var warmStopped <-chan struct{}
		if warm != nil {
			warmStopped = warm.ctx.Done()
		}
		select {
		case f.raSlots <- struct{}{}:
			defer func() { <-f.raSlots }()
			if warm != nil {
				released := make(chan struct{})
				f.bmu.Lock()
				if f.warmRuns == nil {
					f.warmRuns = make(map[*warmTransfer]warmAdmission)
				}
				f.warmRuns[warm] = warmAdmission{ctx: reqCtx, preempt: preempt, demand: fls[0].demand, released: released}
				f.bmu.Unlock()
				defer func() {
					f.bmu.Lock()
					delete(f.warmRuns, warm)
					close(released)
					f.bmu.Unlock()
				}()
			}
		case <-reqCtx.Done():
			fail(reqCtx.Err())
			return
		case <-warmStopped:
			if !warm.stalled.Load() {
				fail(warm.ctx.Err())
				return
			}
		}
	}
	if abandoned() {
		fail(errRunCancelled)
		return
	}

	if reserve != nil {
		// While this run waited for its place, a direct play may have taken a part.
		f.bmu.Lock()
		fls = fls[:min(int64(len(fls)), reserve.cut-first)]
		f.bmu.Unlock()
	}

	traffic := &f.e.rangeTraffic[mode]
	defer func() {
		f.e.logRangeTraffic(ctx, mode)
		origin := core.SourceReadOrigin(ctx)
		f.e.log.Debug("debrid source run ended", "release", f.id, "origin", origin.Component, "reason", origin.Reason, "mode", mode.String(), "offset", first*f.e.block, "cancelled", ctx.Err() != nil || abandoned())
	}()
	start := first * f.e.block
	prefix, _ := ctx.Value(resumedWarmPrefixKey{}).([]byte)
	requestStart := start + int64(len(prefix))
	end := min((first+int64(len(fls)))*f.e.block, f.size) - 1
	// A span run (a seek's first request or adaptive read-ahead longer
	// than the plain limit) may meet a host that serves shorter ranges.
	// Ask once again from the same offset, within both what the host
	// served and the request the run would have made without the span.
	// The served length is remembered with the host's span sample: while
	// the sample lasts, it limits how far later spans enlarge a request.
	// Blocks already published stay as they are; the tail is retired and
	// its waiters fetch again.
	fallback, _ := ctx.Value(spanFallbackKey{}).(int64)
	fallBack := func(err error) bool {
		var short *shortRangeError
		if len(prefix) > 0 || fallback <= 0 || int64(len(fls)) <= fallback || !errors.As(err, &short) {
			return false
		}
		clip := short.last + 1 - short.first
		f.e.spans.clip(short.host, f.e.now(), clip)
		// The answer starts at block i (short's offsets are the wire's, which
		// differ from the file's inside a ZIP member).
		servedBlocks := int64(i) + clip/f.e.block
		keep := max(min(fallback, servedBlocks), int64(i))
		retired, next := int64(len(fls))-keep, max(1, min(fallback, clip/f.e.block))
		f.bmu.Lock()
		if reserve != nil {
			f.endReserveLocked(reserve, first+keep, errRunCancelled, false)
		} else {
			if lane != nil {
				lane.answeredLocked(f, false) // it serves a part only; the reserve stays
			}
			for j := keep; j < int64(len(fls)); j++ {
				if idx := first + j; f.flights[idx] == fls[j] {
					delete(f.flights, idx)
				} else if lane != nil {
					f.withdrawLaneLocked(idx, fls[j])
				}
			}
		}
		f.bmu.Unlock()
		if reserve == nil {
			for _, fl := range fls[keep:] {
				fl.err = errRunCancelled // waiters fetch again
				close(fl.done)
			}
		}
		fls = fls[:keep]
		end = min((first+keep)*f.e.block, f.size) - 1
		fallback = 0 // once
		if mode == fetchReadAhead && slotHeld && retired > 0 && !batched {
			// Ask for what follows now, at a size the host serves, rather
			// than when playback reaches the end of the retry. It takes this
			// run's slot.
			nextCtx := context.WithValue(context.WithValue(runCtx, spanFallbackKey{}, int64(0)), runDoneKey{}, context.CancelFunc(nil))
			if _, started := f.startRun(nextCtx, first+keep, min(retired, next), mode, true); started {
				slotGiven = true
			}
		}
		return true
	}
	// Playback delivery includes time waiting for a usable response and
	// successful partial runs. Metadata probes and durable downloads use
	// independent paths and must not inflate the playback rate.
	measureDelivery := mode == fetchUrgent || mode == fetchReadAhead ||
		(mode == fetchPrefetch && core.SourceReadOrigin(ctx).Component == "playback.reserve")
	if measureDelivery {
		f.delivery.begin(f.e.now())
		defer func() { f.delivery.end(f.e.now()) }()
		httpCtx = context.WithValue(httpCtx, silenceKey{}, &f.silence)
	}
	urgent := mode == fetchUrgent || mode == fetchDurable
	wireCtx := httpCtx
	var stopWire func() bool
	if warm != nil {
		var cancel context.CancelFunc
		wireCtx, cancel = context.WithCancel(httpCtx)
		defer cancel()
		stopWire = context.AfterFunc(warm.ctx, cancel)
		defer stopWire()
		if warm.ctx.Err() != nil {
			cancel()
		}
	}
	recoverWarm := func() bool {
		if warm == nil || urgent || !warm.stalled.Load() || abandoned() {
			return false
		}
		stopWire()
		// Keep the speculative lease through recovery. A queued warm must
		// not take its place while this range needs a primary and a hedge.
		wireCtx = httpCtx
		urgent = true
		return true
	}
	recoverWarm() // the range may have stalled while queued for a slot
	body, tm, served, err := f.rangeGet(wireCtx, requestStart, end, urgent)
	if err != nil && recoverWarm() {
		body, tm, served, err = f.rangeGet(wireCtx, requestStart, end, urgent)
	}
	if fallBack(err) {
		if len(fls) == 0 {
			return // the host served less than a block; every waiter fetches again
		}
		body, tm, served, err = f.rangeGet(wireCtx, requestStart, end, urgent)
	}
	if err == nil {
		remaining.Store(end + 1 - requestStart)
		if lane != nil {
			f.bmu.Lock()
			lane.answeredLocked(f, true)
			f.bmu.Unlock()
		}
	}
	if err == nil && isAnalysisRead(reqCtx) {
		body = &analysisBody{ReadCloser: body, counters: &f.analysis, totals: &f.e.svc.analysisTotals, ctx: reqCtx}
	}
	if err != nil {
		if ctx.Err() == nil && !abandoned() && !errors.Is(err, ErrProviderMediaRefused) {
			f.e.log.Warn("debrid range failed", "release", f.id, "offset", start, "origin", core.SourceReadOrigin(ctx).Component, "reason", core.SourceReadOrigin(ctx).Reason, "mode", mode.String(), "err", sanitize(err))
		}
		fail(err)
		return
	}
	defer func() {
		if body != nil {
			body.Close()
		}
	}()
	f.bmu.Lock()
	f.ttfbs[f.ttfbNext%uint64(len(f.ttfbs))] = tm.ttfb
	f.ttfbNext++
	f.bmu.Unlock()
	var got int64
	began := f.e.now()
	bodyRetries := 0
	var received bool
	accountSample, _ := ctx.Value(accountSampleKey{}).(bool)
	measureAccount := accountSample && served.provider != "" && end+1-start >= minAccountSampleBytes &&
		(mode == fetchUrgent || mode == fetchReadAhead) && f.playback.Load() > 0
	var bodyElapsed, firstBodyWait, firstBlockElapsed time.Duration
	measureSpan := served.host != "" && !isAnalysisRead(ctx) &&
		(mode == fetchUrgent || mode == fetchReadAhead) && f.playback.Load() > 0
	var stopped bool
	live := liveSample{at: f.e.now()}
	for ; i < len(fls); i++ {
		idx := first + int64(i)
		if reserve != nil && reserve.ended(f, idx) {
			break
		}
		live.note(f, got)
		buf := make([]byte, f.blockLen(idx))
		var blockAt time.Time
		filled := 0
		if i == 0 {
			filled = copy(buf, prefix)
		}
		resuming := i == 0 && filled > 0
		for {
			blockAt = f.e.now()
			var n, partial int
			if !resuming && (measureAccount || measureSpan) && bodyRetries == 0 {
				dst := buf
				if i == 0 {
					// The first byte may already be buffered by the hedge.
					// Either way, exclude the wait for it from the sample.
					firstAt := f.e.now()
					n, err = io.ReadFull(body, dst[:1])
					received = received || n > 0
					partial, n = n, 0
					firstBodyWait = f.e.now().Sub(firstAt)
					if err == nil {
						dst = dst[1:]
					}
				}
				if err == nil {
					readAt := f.e.now()
					n, err = io.ReadFull(body, dst)
					elapsed := f.e.now().Sub(readAt)
					bodyElapsed += elapsed
					if i == 0 {
						firstBlockElapsed = elapsed
					}
				}
			} else {
				n, err = io.ReadFull(body, buf[filled:])
			}
			if warm != nil || resuming {
				filled += n
				if err != nil && recoverWarm() {
					// Keep every byte already read, even inside this block.
					body.Close()
					body, tm, served, err = f.rangeGet(wireCtx, idx*f.e.block+int64(filled), end, urgent)
					if err == nil {
						continue
					}
					break
				}
			}
			received = received || n > 0
			if batched && reqCtx.Err() != nil {
				err = reqCtx.Err()
			}
			if err != nil && warm == nil {
				traffic.discarded.Add(int64(n + partial))
			}
			if err == nil || abandoned() || core.IsSubtitleRead(ctx) || bodyRetries >= maxRangeAttempts-1 || errors.Is(err, errFirstByteStalled) {
				// A first byte that outlasted the plugin first-byte wait used the
				// retry budget already; asking again would hold for it again.
				break
			}
			// Headers and the first byte can succeed before the CDN drops
			// the body. Keep completed blocks; refetch the incomplete block
			// from its exact offset instead of replacing the whole release.
			body.Close()
			bodyRetries++
			if isConnReset(err) {
				p, _ := f.payload()
				f.e.reduceHostCap(p.URL)
			}
			f.e.log.Warn("debrid body interrupted; retrying same file", "release", f.id,
				"offset", idx*f.e.block, "attempt", bodyRetries, "err", sanitize(err))
			p, gen := f.payload()
			if errors.Is(err, errBodyStalled) && served.host != "" &&
				!p.IsDirect() && !p.IsPluginProvider() &&
				served.provider == p.Provider && served.host == urlHost(p.URL) {
				// Valid headers do not prove that this host can deliver a block.
				// Route a stalled body through the same bounded recovery as a
				// failed connection, preserving the first incomplete offset.
				f.reroute(reqCtx, p.URL, gen, idx*f.e.block)
			} else if bodyRetries == 1 {
				f.moveFromHost(reqCtx, gen)
			}
			retryCtx := wireCtx
			resume := idx*f.e.block + int64(filled)
			if received && p.PluginStream {
				retryCtx = context.WithValue(retryCtx, pluginBodyStartedKey{}, true)
			}
			body, tm, served, err = f.rangeGet(retryCtx, resume, end, urgent)
			if fallBack(err) {
				if i == len(fls) {
					// Everything the fallback keeps is published.
					body, err, stopped = nil, nil, true
					break
				}
				body, tm, served, err = f.rangeGet(retryCtx, resume, end, urgent)
			}
			if err != nil {
				break
			}
		}
		if stopped {
			break
		}
		if err != nil {
			if ctx.Err() != nil || abandoned() {
				if (warm != nil || resuming) && filled > 0 && filled < len(buf) {
					fls[i].prefix = buf[:filled:filled]
				}
				err = errRunCancelled
			} else {
				err = fmt.Errorf("debrid: read %s: %w: %w", f.name(), core.ErrSourceUnavailable, sanitize(err))
				if core.SourceRetryAt(err).IsZero() {
					f.e.log.Warn("debrid range failed", "release", f.id, "offset", idx*f.e.block, "runOffset", first*f.e.block, "origin", core.SourceReadOrigin(ctx).Component, "reason", core.SourceReadOrigin(ctx).Reason, "mode", mode.String(), "err", err)
				}
			}
			fail(err)
			break
		}
		if warm != nil {
			warm.progress.Store(int64(time.Since(warm.started)))
		}
		fls[i].data = buf
		if idx == 0 {
			fls[i].received.Store(true)
		}
		if i == 0 && stopCallerWatch != nil {
			stopCallerWatch()
		}
		if served.host != "" {
			// A block this edge delivered whole is evidence it can carry
			// a replay (recentEdges); header-only answers never get here.
			now := f.e.now()
			// Match the alternate-edge probe's delivery floor.
			flowing := now.Sub(blockAt) <= time.Duration(len(buf))*time.Second/(1<<20)
			f.e.recent.recordDelivery(served.provider, served.host, now, flowing)
		}
		f.hasMedia.Store(true)
		got += int64(len(buf))
		traffic.delivered.Add(int64(len(buf)))
		if measureDelivery {
			f.delivery.received(int64(len(buf)))
		}
		// Publish a completed body sample before waking the next range.
		// Admission and retry delays are not per-connection throughput.
		if i == len(fls)-1 && bodyRetries == 0 && got >= 2*f.e.block {
			if elapsed := f.e.now().Sub(began); elapsed > 0 {
				f.bmu.Lock()
				f.tput = ewma(f.tput, float64(got)/elapsed.Seconds(), f.tput == 0)
				f.bmu.Unlock()
			}
		}
		remaining.Store(max(0, end+1-(idx*f.e.block+int64(len(buf)))))
		f.e.stats.fetched.Add(1)
		f.e.stats.bytes.Add(int64(len(buf)))
		if pl, _ := f.payload(); pl.Provider != "" {
			f.e.stats.addProviderBytes(pl.Provider, int64(len(buf)))
		}
		if reserve != nil {
			reserve.next.Store(idx + 1)
		}
		if !f.publish(ctx, idx, fls[i], mode) {
			f.endRun(first, fls, i+1, reserve)
			break
		}
		// A published block belongs to the cache and its readers now; do
		// not keep it alive until the rest of a long run has arrived.
		fls[i] = nil
	}
	if err != nil || bodyRetries != 0 || ctx.Err() != nil || reqCtx.Err() != nil || httpCtx.Err() != nil {
		bodyElapsed = 0
	}
	if measureSpan && tm.headerWait > 0 && bodyElapsed > firstBlockElapsed && got > f.e.block {
		// Some edges flush headers or a byte and then wait for the
		// media. Estimate transfer from later blocks so that wait is
		// counted as startup, less the first block's normal transfer.
		transfer := bodyElapsed - firstBlockElapsed
		firstBlockTransfer := time.Duration(float64(transfer) * float64(f.e.block-1) / float64(got-f.e.block))
		startup := tm.headerWait + tm.bodyWait + firstBodyWait + max(0, firstBlockElapsed-firstBlockTransfer)
		f.e.spans.record(served.host, f.e.now(), startup, transfer, got-f.e.block)
	}
	if !measureAccount {
		bodyElapsed = 0
	}
	f.e.svc.recordStream(served.provider, tm.connect, tm.ttfb, got, bodyElapsed)
}

// An abandoned background run may finish a small remainder to retain a
// warm connection, but only until foreground admission needs that host.
const (
	minYieldDrainBytes = 1 << 20
	maxYieldDrainBytes = 4 << 20
	yieldDrainWait     = 750 * time.Millisecond
)

type fetchModeKey struct{}
type fetchPreemptKey struct{}
type fileWarmYieldKey struct{}
type resumedWarmPrefixKey struct{}
type tailPrefetchKey struct{}

func isTailPrefetch(ctx context.Context) bool {
	v, _ := ctx.Value(tailPrefetchKey{}).(bool)
	return v
}

// readPriorityKey carries caller admission through workers detached from a
// request's cancellation. The callback preserves warm-up promotion to Play.
type readPriorityKey struct{}
type playheadDemandKey struct{}
type accountSampleKey struct{}
type pluginReadCallerKey struct{}
type pluginBodyStartedKey struct{}

func withAccountSample(run, caller context.Context) context.Context {
	if !callerUrgent(caller) || core.IsPlaybackProbe(caller) {
		return run
	}
	if read := core.PlaybackReadFrom(caller); read.PlayID != "" {
		run = core.WithPlaybackRead(run, read)
	}
	return context.WithValue(run, accountSampleKey{}, true)
}

func callerUrgent(ctx context.Context) bool {
	if core.IsUnattendedMedia(ctx) {
		return false
	}
	if priority, ok := ctx.Value(readPriorityKey{}).(func() bool); ok {
		return priority()
	}
	return !core.SpeculativeIndexerWork(ctx) && !core.IsBackgroundCheck(ctx) && !isAnalysisRead(ctx)
}

func inheritReadPriority(dst, src context.Context) context.Context {
	origin := core.SourceReadOrigin(src)
	dst = core.WithReadOrigin(dst, origin.Component, origin.Reason)
	if core.IsPlaybackProbe(src) {
		dst = core.WithPlaybackProbe(dst)
	}
	if core.IsWarmExtras(src) {
		dst = core.WithWarmExtras(dst)
	}
	if core.IsReleaseHealthCheck(src) {
		dst = core.WithReleaseHealthCheck(dst)
	}
	if core.IsUnattendedMedia(src) {
		dst = core.WithUnattendedMedia(dst)
	}
	if core.DownloadRange(src) {
		dst = core.WithDownloadRange(dst)
	}
	// A detached range worker can refresh or reacquire a stale source.
	// Keep the caller's add permission, including live Play promotion.
	dst = context.WithValue(dst, inheritedAddPermissionKey{}, src)
	dst = context.WithValue(dst, pressedPlayKey{}, func() bool { return pressedPlay(src) })
	return context.WithValue(dst, readPriorityKey{}, func() bool { return callerUrgent(src) })
}

type pressedPlayKey struct{}

// pressedPlay reports work for a Play that somebody has pressed, also when it
// runs on a context detached from it.
func pressedPlay(ctx context.Context) bool {
	if pressed, ok := ctx.Value(pressedPlayKey{}).(func() bool); ok {
		return pressed()
	}
	return core.ExplicitPlay(ctx) && !core.IsSpeculative(ctx) && !core.IsWarmExtras(ctx) && !isTailPrefetch(ctx)
}

// gateUrgent distinguishes playhead/probe reads from speculative ranges.
func gateUrgent(ctx context.Context) bool {
	if core.IsUnattendedMedia(ctx) {
		return false
	}
	if demand, _ := ctx.Value(playheadDemandKey{}).(*atomic.Bool); demand != nil && demand.Load() {
		return true
	}
	if ctx.Value(directTailKey{}) != nil {
		return false
	}
	if core.IsAwaitedText(ctx) {
		return true
	}
	mode, ok := ctx.Value(fetchModeKey{}).(fetchMode)
	return (!ok || mode == fetchUrgent || mode == fetchDurable || mode == fetchMetadata) && callerUrgent(ctx)
}

func (f *remoteFile) yieldDrainBytes() int64 {
	f.bmu.Lock()
	tput := f.tput
	f.bmu.Unlock()
	return min(int64(maxYieldDrainBytes), max(int64(minYieldDrainBytes), int64(tput/4)))
}

// keepWarmOnYield aborts abandoned foreground ranges immediately. Background
// drains retain their normal cap slot and are preemptible before any new
// foreground request enters even the per-file admission queue.
func (f *remoteFile) keepWarmOnYield(abandoned context.Context, finished <-chan struct{}, remaining *atomic.Int64, mode fetchMode, cancel context.CancelFunc) {
	select {
	case <-abandoned.Done():
	case <-finished:
		return
	}
	if rem := remaining.Load(); mode == fetchUrgent || rem < 0 || rem > f.yieldDrainBytes() || f.ctx.Err() != nil {
		cancel()
		return
	}
	f.urgentMu.Lock()
	sig := f.yieldSig
	seeking := f.urgentWait > 0
	f.urgentMu.Unlock()
	if seeking {
		cancel()
		return
	}
	p, _ := f.payload()
	release, ok := f.e.gate.tryDrain(dialAddr(p.URL), cancel)
	if !ok {
		cancel()
		return
	}
	defer release()
	t := time.NewTimer(yieldDrainWait)
	defer t.Stop()
	select {
	case <-finished:
	case <-t.C:
		cancel()
	case <-sig:
		cancel()
	case <-f.ctx.Done():
		cancel()
	}
}

func (f *remoteFile) isRateLimited() bool {
	p, _ := f.payload()
	return errors.Is(f.checkMediaPause(p.Provider, p.URL), ErrRateLimited) ||
		f.e.torBoxViewerPaused(p.Provider, p.URL)
}

// prefetch warms byte ranges into the cache with bounded concurrency.
func (f *remoteFile) prefetch(ctx context.Context, ranges [][2]int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tail := isTailPrefetch(ctx)
	if !tail && f.playback.Load() > 0 {
		return nil
	}
	p, _ := f.payload()
	if err := f.checkRangePause(ctx, p.Provider, p.URL); err != nil {
		return err
	}
	maxRun, _, _ := f.e.tuning()
	if !tail && !core.IsEncoderWarm(ctx) && !core.IsWarmExtras(ctx) && !core.IsSubtitleRead(ctx) &&
		(!core.HasWarmReadWindow(ctx) || core.SourceReadOrigin(ctx).Component == "playback.reserve") {
		ctx = withKeepOnly(ctx)
	}
	if core.IsUnattendedMedia(ctx) {
		return f.prefetchSerial(ctx, ranges, f.backgroundRun(maxRun))
	}
	// An overlapping startup run may straddle the first media Range. Bound
	// the retained prefix even when the owner configured very large chunks.
	if core.SourceReadOrigin(ctx).Component == "playback.reserve" {
		return f.prefetchSerial(ctx, ranges, f.backgroundRun(maxRun))
	}
	if core.HasWarmReadWindow(ctx) {
		maxRun = min(maxRun, max(1, int64(8<<20)/f.e.block))
	}

	var wg sync.WaitGroup
	errc := make(chan error, 1)
	for _, r := range ranges {
		if r[1] <= r[0] {
			continue
		}
		for idx := r[0] / f.e.block; ctx.Err() == nil && idx*f.e.block < r[1] && idx < f.nblocks; {
			if f.present(idx) {
				idx++
				continue
			}
			n := min(maxRun, (r[1]-idx*f.e.block+f.e.block-1)/f.e.block, f.nblocks-idx)
			wg.Add(1)
			go func(idx, n int64) {
				defer wg.Done()
				// Wait for the whole run, not just its first block.
				for i := idx; i < idx+n; i++ {
					if !tail && f.playback.Load() > 0 {
						return // let a running range finish, but start no competing runs
					}
					f.bmu.Lock()
					fl := f.flights[i]
					f.bmu.Unlock()
					if f.onDisk(i) {
						continue
					}
					if fl != nil {
						select {
						case <-fl.done:
						case <-ctx.Done():
							select {
							case errc <- ctx.Err():
							default:
							}
							return
						}
						if fl.err == nil {
							f.keep(ctx, i, fl.data)
							continue
						}
					}
					data, err := f.block(ctx, i, fetchPrefetch, idx+n-i, ctx, nil)
					if err != nil {
						select {
						case errc <- err:
						default:
						}
						return
					}
					core.AddPrefetchBytes(ctx, len(data))
					f.keep(ctx, i, data)
				}
			}(idx, n)
			idx += n
		}
	}
	wg.Wait()
	select {
	case err := <-errc:
		return err
	default:
		return ctx.Err()
	}
}

// ---------------------------------------------------------------------------
// HTTP.

type timing struct {
	connect, ttfb        time.Duration
	headerWait, bodyWait time.Duration
}

// rangeGet requests bytes [start, end] and returns the body positioned at
// start, retrying transient failures and renewing links that expire in use.
// Provider refresh can confirm core.ErrOriginalLost. Error responses can also
// report core.ErrArticleMissing (a missing file) or core.ErrArticleCorrupt
// (the file is not what the payload describes).
func (f *remoteFile) rangeGet(ctx context.Context, start, end int64, urgent bool) (result io.ReadCloser, measured timing, served servedBy, resultErr error) {
	if _, ok := ctx.Value(fetchModeKey{}).(fetchMode); !ok {
		mode := fetchPrefetch
		if urgent {
			mode = fetchUrgent
		}
		ctx = context.WithValue(ctx, fetchModeKey{}, mode)
	}
	origin := core.SourceReadOrigin(ctx)
	if origin.Component == "" {
		origin = core.ReadOrigin{Component: "debrid", Reason: "source API"}
	}
	mode, _ := ctx.Value(fetchModeKey{}).(fetchMode)
	f.e.log.Debug("debrid source read", "release", f.id, "origin", origin.Component, "reason", origin.Reason, "mode", mode.String(), "offset", start, "end", end)

	demandRead := func() bool { return urgent || (mode == fetchMetadata && gateUrgent(ctx)) }
	background := core.IsUnattendedMedia(ctx)
	if background {
		select {
		case f.e.backgroundRange <- struct{}{}:
		case <-ctx.Done():
			return nil, timing{}, servedBy{}, ctx.Err()
		}
		defer func() {
			release := func() { <-f.e.backgroundRange }
			if resultErr == nil && result != nil {
				result = &providerBody{ReadCloser: result, release: release}
			} else {
				release()
			}
		}()
	}
	if isAnalysisRead(ctx) && f.e.svc != nil {
		totals := &f.e.svc.analysisTotals
		totals.active.Add(1)
		release := func() {}
		defer func() {
			done := func() { release(); totals.active.Add(-1) }
			if resultErr == nil && result != nil {
				result = &analysisActiveBody{ReadCloser: result, done: done}
			} else {
				done()
			}
		}()
		payload, _ := f.payload()
		readCtx, done, err := f.e.svc.beginAnalysisRange(ctx, payload.Provider)
		if err != nil {
			return nil, timing{}, servedBy{}, err
		}
		ctx = readCtx
		release = done
	}
	var lastErr error
	rerouted := false // the previous attempt failed over to another node: no pause
	for attempt := 0; attempt < maxRangeAttempts; attempt++ {
		if background {
			payload, _ := f.payload()
			if err := f.checkRangePause(ctx, payload.Provider, payload.URL); err != nil {
				return nil, timing{}, servedBy{}, err
			}
			if wait := time.Until(f.e.backgroundNext); wait > 0 {
				if err := sleep(ctx, wait); err != nil {
					return nil, timing{}, servedBy{}, err
				}
			}
		}
		if isAnalysisRead(ctx) {
			payload, _ := f.payload()
			if f.e.svc == nil {
				return nil, timing{}, servedBy{}, analysisUnavailable()
			}
			if err := f.e.svc.paceAnalysis(ctx, payload.Provider); err != nil {
				return nil, timing{}, servedBy{}, err
			}
		}
		// One snapshot for the whole request: its URL, provider account
		// and replay marker cannot straddle an adopt between two reads.
		snap, gen, err := f.link(ctx, false)
		if err != nil {
			return nil, timing{}, servedBy{}, err
		}
		u := snap.URL
		if !core.IsSubtitleRead(ctx) && attempt == 0 && f.e.backoff != nil && f.e.backoff.down(urlHost(u)) && f.rerouteHost(ctx, u, gen, start, true) {
			// The link points at a node other requests just found dead.
			if snap, gen, err = f.link(ctx, false); err != nil {
				return nil, timing{}, servedBy{}, err
			}
			u = snap.URL
		}
		payload := snap
		if isAnalysisRead(ctx) {
			if err := f.e.svc.checkAnalysisAccount(payload.Provider); err != nil {
				return nil, timing{}, servedBy{}, err
			}
		}
		if err := f.checkRangePause(ctx, payload.Provider, u); err != nil {
			return nil, timing{}, servedBy{}, err
		}
		shares, try := f.sharesServerErrors(ctx, payload.Provider, background), false
		if shares {
			if err := f.serverErrors.wait(ctx); errors.Is(err, errServerStillFails) {
				lastErr, rerouted = err, true
				continue
			} else if err != nil {
				return nil, timing{}, servedBy{}, err
			}
		}
		if attempt > 0 && !rerouted {
			if err := sleep(ctx, time.Duration(attempt*attempt)*150*time.Millisecond); err != nil {
				return nil, timing{}, servedBy{}, err
			}
		}
		rerouted = false
		var replayRead bool
		// prepare derives the request context from the link it sends:
		// routing, replay marker and, for a short link, its expiry check.
		prepare := func() context.Context {
			rctx := context.WithValue(ctx, fileWarmYieldKey{}, f)
			ext := strings.TrimPrefix(path.Ext(payload.Name()), ".")
			if nzb.IsVideoExt(ext) {
				rctx = context.WithValue(rctx, videoRangeKey{}, true)
			}
			// One flag for both lanes: the mark that mints the request with a
			// redirect-refusing client also decides who answers its 3xx below.
			replayRead = !payload.IsDirect() && !payload.IsPluginProvider() && payload.OnReplayEdge
			if payload.IsDirect() || payload.IsPluginProvider() {
				rctx = withDirect(rctx, payload)
			} else {
				rctx = f.e.providerMediaContext(rctx, payload.Provider, payload.URL)
				rctx = f.e.svc.withProviderLinkDNS(rctx, payload, u)
				if replayRead {
					rctx = withReplay(rctx)
				}
			}
			if p := payload; p.hardExpiry() {
				rctx = context.WithValue(rctx, linkExpiredKey{}, func() bool { return f.e.svc.expired(p) })
			}
			return rctx
		}
		rctx := prepare()
		if isAnalysisRead(ctx) {
			f.analysis.requests.Add(1)
			f.e.svc.analysisTotals.requests.Add(1)
		}
		wireStart, wireEnd, wireSize := payload.wireRange(start, end)
		relinkFailed, replaced := false, false
		allDebridMedia := func() bool {
			if f.e.svc == nil || payload.IsDirect() || payload.IsPluginProvider() {
				return false
			}
			e := f.e.svc.entryByID(payload.Provider)
			return e != nil && e.config().Kind == config.DebridAllDebrid
		}
		if background {
			// Keep the old small-range spacing and bound the gap at the
			// previous default full request's delay. The background slot
			// still serializes bodies and TorBox paces every request.
			blocks := (end-start)/f.e.block + 1
			charged := min(blocks, max(1, int64(defaultMaxRunBytes)/f.e.block))
			f.e.backgroundNext = time.Now().Add(time.Duration(charged) * 100 * time.Millisecond)
		}
		began := f.e.now()
		resp, tm, err := f.e.get(rctx, u, wireStart, wireEnd, wireSize, urgent, f.conns, func() (admittedRequest, error) {
			if shares && !try {
				var err error
				if try, err = f.serverErrors.claim(); err != nil {
					return admittedRequest{}, err
				}
			}
			// A link can expire while the request waits for a connection:
			// take one new link before sending, never the old. Past its
			// refresh point alone it is still sent.
			f.mu.Lock()
			expired := f.expiredGen == gen
			f.mu.Unlock()
			if expired {
				return admittedRequest{}, errLinkExpired
			}
			if err := f.checkRangePause(ctx, payload.Provider, u); err != nil {
				relinkFailed = true
				return admittedRequest{}, err
			}
			if !payload.hardExpiry() || !f.e.svc.expired(payload) {
				return admittedRequest{rctx, u, wireStart, wireEnd, wireSize}, nil
			}
			if replaced {
				return admittedRequest{}, errLinkExpired // the replacement expired too: retry
			}
			next, g, err := f.link(ctx, false)
			if err == nil && isAnalysisRead(ctx) {
				err = f.e.svc.checkAnalysisAccount(next.Provider)
			}
			if err == nil {
				err = f.checkRangePause(ctx, next.Provider, next.URL)
			}
			if err != nil {
				relinkFailed = true
				return admittedRequest{}, err
			}
			replaced = true
			snap, payload, gen, u = next, next, g, next.URL
			rctx = prepare()
			wireStart, wireEnd, wireSize = payload.wireRange(start, end)
			return admittedRequest{rctx, u, wireStart, wireEnd, wireSize}, nil
		})
		if shares {
			status := 0
			if err == nil && resp.Header.Get("Retry-After") == "" { // a named time to wait is a pause (pauseMedia)
				status = resp.StatusCode
			}
			f.serverErrors.answered(try, status)
		}
		if err == nil {
			silenceFrom(ctx).answered(time.Now(), resp.StatusCode)
		}
		if errors.Is(err, errServerAsked) {
			attempt-- // nothing was sent
			rerouted = true
			continue
		}
		if relinkFailed || errors.Is(err, errLinkMoved) || errors.Is(err, ErrProviderMediaRefused) {
			return nil, tm, servedBy{}, err // as a failed link above
		}
		if errors.Is(err, errLinkExpired) {
			lastErr, rerouted = err, true // next attempt relinks at once
			continue
		}
		if err != nil && isAnalysisRead(ctx) && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
			f.analysis.errors.Add(1)
			if f.e.svc != nil {
				f.e.svc.analysisTotals.errors.Add(1)
			}
		}
		if err != nil {
			var hostThrottle *torBoxHostThrottle
			if errors.As(err, &hostThrottle) {
				if core.IsSubtitleRead(ctx) {
					return nil, tm, servedBy{}, err
				}
				if f.e.torBoxBackground(rctx, payload.Provider) {
					if f.reroute(rctx, hostThrottle.origin, gen, start) {
						lastErr, rerouted = err, true
						continue
					}
					return nil, tm, servedBy{}, err
				}
				// Demand reads need another provider even when TorBox can
				// still mint links while this download host is cooling down.
				if attempt == 0 && demandRead() && f.e.svc != nil && len(f.e.svc.active()) > 1 && f.moveFromHost(ctx, gen) {
					lastErr, rerouted = err, true
					continue
				}
				if gateUrgent(rctx) && providerPlayback(rctx) && f.reroute(ctx, hostThrottle.origin, gen, start) {
					lastErr, rerouted = err, true
					continue
				}
				return nil, tm, servedBy{}, err
			}
			if errors.Is(err, core.ErrBudgetExhausted) || background &&
				(errors.Is(err, ErrRateLimited) || errors.Is(err, core.ErrDebridThrottled)) {
				return nil, tm, servedBy{}, err
			}
			if ctx.Err() != nil {
				return nil, tm, servedBy{}, ctx.Err()
			}
			if core.IsSubtitleRead(ctx) {
				return nil, tm, servedBy{}, err
			}
			lastErr = err
			if errors.Is(err, core.ErrStreamLimit) {
				continue
			}
			// A still-valid signed URL can point at a dead CDN node. Resume
			// this range on a fresh link on a live node, for read-ahead and
			// prefetch too: they meet the dead node first. A network outage
			// never establishes that the file is missing.
			if f.rerouteHost(ctx, u, gen, start, isConnRefused(err)) {
				rerouted = true
				continue
			}
			if !payload.IsDirect() && !payload.IsPluginProvider() {
				if refusal := f.e.accountMediaRefusal(payload.Provider); refusal != nil {
					return nil, tm, servedBy{}, refusal
				}
			}
			if isConnRefused(err) && f.e.backoff != nil && f.e.backoff.down(urlHost(u)) {
				// No other route for now and the node refuses connections:
				// hand the session its failover instead of more refusals.
				break
			}
			continue
		}
		switch {
		case payload.Kind == config.DebridDebrider && debriderMediaRefused(resp.StatusCode):
			resp.Body.Close()
			if core.IsSubtitleRead(ctx) {
				return nil, tm, servedBy{}, core.ErrNotAvailable
			}
			after, _ := retryafter.Parse(resp.Header.Get("Retry-After"), f.e.now(), maxAccountPause)
			lastErr = fmt.Errorf("debrider: media HTTP %d: %w", resp.StatusCode, core.ErrSourceUnavailable)
			if after > 0 || resp.StatusCode == http.StatusTooManyRequests {
				if background {
					return nil, tm, servedBy{}, f.e.pauseBackgroundMedia(payload.Provider, u, resp.StatusCode, after)
				}
				lastErr = f.pauseMedia(payload.Provider, u, resp.StatusCode, after)
			} else if attempt == 0 {
				// Retry the range once. A successful lookup returns the
				// same authenticated route and cannot repair a media failure.
				continue
			}
			if !background && f.moveFromHost(ctx, gen) {
				rerouted = true
				continue
			}
			return nil, tm, servedBy{}, lastErr
		case (f.hasMedia.Load() || resp.StatusCode/100 == 4 && payload.redirectedFromAddon()) &&
			expiredRangeResponse(resp, wireStart, wireSize):
			resp.Body.Close()
			if core.IsSubtitleRead(ctx) {
				return nil, tm, servedBy{}, core.ErrNotAvailable
			}
			f.rejectMediaLink(ctx, payload, gen, start)
			lastErr = core.ErrSourceUnavailable
			rerouted = true // refresh and retry the same range without the retry delay
		case resp.StatusCode == http.StatusPartialContent:
			if err := checkPartialResponse(resp, wireStart, wireEnd, wireSize); err != nil {
				resp.Body.Close()
				if err == errMissingContentRange && !core.IsSubtitleRead(ctx) && f.reroute(ctx, u, gen, start) {
					lastErr, rerouted = err, true
					continue
				}
				if short, ok := err.(*shortRangeError); ok {
					short.host = resp.Request.URL.Host
					f.mu.Lock()
					if f.gen == gen {
						f.spanHost, f.spanGen = short.host, gen
					}
					f.mu.Unlock()
				}
				return nil, tm, servedBy{}, directMediaError(payload, err)
			}
			if !payload.IsDirect() {
				served.provider = payload.Provider
			}
			if !payload.IsDirect() && !payload.IsPluginProvider() {
				// This edge answered with the right bytes. It becomes a
				// replay candidate only when a reader finishes the block.
				served.host = resp.Request.URL.Host
			}
			f.mu.Lock()
			if payload.IsDirect() && f.gen == gen {
				if final := resp.Request.URL.String(); final != u {
					// Read the addon's redirect target directly until it fails.
					f.pl.URL = final
					f.notifyAddonTargetLocked()
				}
				if st, _ := resp.Request.Context().Value(directHopStateKey{}).(*directHopState); st != nil && st.unsafe {
					f.pl.DirectRedirectUnsafe = true
				}
				f.pl.directUnresolved = false
			}
			if served.host != "" && f.gen == gen {
				f.spanHost, f.spanGen = served.host, gen
			}
			f.linkFails = 0
			if f.gen == gen {
				f.torBoxRenewals, f.torBoxEdgeTried = 0, false
			}
			f.mediaHealthyKey = mediaPauseKey(payload.Provider, u)
			f.mu.Unlock()
			f.e.mediaThrottleRecovered(payload.Provider, began)
			return resp.Body, tm, served, nil
		case resp.StatusCode == http.StatusOK && wireStart == 0 && resp.ContentLength == wireSize && !rangeErrorDocument(resp):
			// A server that ignores Range but serves exactly this file.
			f.mu.Lock()
			f.mediaHealthyKey = mediaPauseKey(payload.Provider, u)
			if f.gen == gen {
				f.torBoxRenewals, f.torBoxEdgeTried = 0, false
			}
			f.mu.Unlock()
			if !payload.IsDirect() {
				served.provider = payload.Provider
				if !payload.IsPluginProvider() && resp.Request != nil {
					served.host = resp.Request.URL.Host
				}
			}
			f.e.mediaThrottleRecovered(payload.Provider, began)
			return readCloser{Reader: io.LimitReader(resp.Body, end+1), Closer: resp.Body}, tm, served, nil
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
			resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusOK:
			// A 200 that is not this file (hosters answer dead links with an
			// HTML page) is a dead link too, not corrupt media.
			f.e.drainRange(ctx, resp)
			if core.IsSubtitleRead(ctx) {
				return nil, tm, servedBy{}, core.ErrNotAvailable
			}
			// Count each link generation once: concurrent requests that
			// failed on a link someone is already replacing just retry.
			f.mu.Lock()
			if gen != f.failedGen {
				f.failedGen = gen
				f.linkFails++
			}
			fails := f.linkFails
			f.mu.Unlock()
			if fails > maxLinkFailures {
				failure := core.ErrSourceUnavailable
				if payload.IsDirect() || payload.IsPluginProvider() {
					failure = core.ErrArticleMissing
				}
				return nil, tm, servedBy{}, directMediaError(payload, fmt.Errorf("debrid: link for %s keeps failing (HTTP %d): %w", f.name(), resp.StatusCode, failure))
			}
			if payload.IsDirect() && payload.OnDemand && payload.URL == payload.Link {
				return nil, tm, servedBy{}, core.SourceUnavailable("the add-on's link stopped working")
			}
			if _, _, err := f.link(ctx, true, gen); err != nil {
				return nil, tm, servedBy{}, err
			}
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
			f.e.drainRange(ctx, resp)
			return nil, tm, servedBy{}, fmt.Errorf("debrid: %s is shorter than expected: %w", f.name(), core.ErrArticleCorrupt)
		case resp.StatusCode == http.StatusNoContent && allDebridMedia():
			resp.Body.Close()
			after, _ := retryafter.Parse(resp.Header.Get("Retry-After"), f.e.now(), analysisPauseLimit)
			if background {
				return nil, tm, servedBy{}, f.e.pauseBackgroundMedia(payload.Provider, u, resp.StatusCode, after)
			}
			if core.IsSubtitleRead(ctx) {
				return nil, tm, servedBy{}, f.e.recordMediaPause(payload.Provider, u, resp.StatusCode, after)
			}
			return nil, tm, servedBy{}, f.pauseMedia(payload.Provider, u, resp.StatusCode, after)
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			ra, _ := retryafter.Parse(resp.Header.Get("Retry-After"), f.e.now(), maxAccountPause)
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			if resp.StatusCode == http.StatusTooManyRequests || ra > 0 {
				// Error bodies can stall too. Headers establish the pause;
				// do not wait to drain an unneeded body on the Play path.
				resp.Body.Close()
				if resp.StatusCode == http.StatusTooManyRequests {
					if isAnalysisRead(ctx) {
						f.analysis.errors.Add(1)
						if f.e.svc != nil {
							f.e.svc.analysisTotals.errors.Add(1)
						}
					}
					if !background && attempt == 0 && demandRead() && ra > 0 && ra <= maxDemandMediaPause &&
						(payload.IsDirect() || f.e.svc == nil || f.e.svc.entryByID(payload.Provider) == nil) {
						f.pauseMedia(payload.Provider, u, resp.StatusCode, ra)
						jitter := time.Duration(uint64(start)%250) * time.Millisecond
						if err := sleep(ctx, ra+jitter); err != nil {
							return nil, tm, servedBy{}, err
						}
						continue
					}
				}
				// A rate-limited CDN cannot become a healthy candidate by
				// retrying each block four times before Retry-After expires.
				// Share its pause across this account's files, return promptly
				// to source selection, and preserve transient classification.
				if isAnalysisRead(ctx) && f.e.svc != nil {
					f.e.svc.pauseAnalysisAccount(payload.Provider, ra)
				}
				if background {
					if resp.Request != nil && urlHost(resp.Request.URL.String()) != urlHost(u) {
						f.e.pauseBackgroundMedia(payload.Provider, resp.Request.URL.String(), resp.StatusCode, ra)
					}
					return nil, tm, servedBy{}, f.e.pauseBackgroundMedia(payload.Provider, u, resp.StatusCode, ra)
				}
				if core.IsSubtitleRead(ctx) {
					return nil, tm, servedBy{}, f.e.recordMediaPause(payload.Provider, u, resp.StatusCode, ra)
				}
				pauseErr := f.pauseMedia(payload.Provider, u, resp.StatusCode, ra)
				if resp.Request != nil && urlHost(resp.Request.URL.String()) != urlHost(u) {
					f.e.pauseMedia(payload.Provider, resp.Request.URL.String(), resp.StatusCode, ra)
				}
				demand := demandRead()
				if demand {
					f.e.mediaThrottleImpact(ctx, payload.Provider, pauseErr)
				}
				if resp.StatusCode == http.StatusTooManyRequests && attempt == 0 && demand && !payload.IsDirect() && f.e != nil && f.e.svc != nil && len(f.e.svc.active()) > 1 {
					if _, _, rerr := f.link(ctx, true, gen); rerr == nil {
						if np, _ := f.payload(); np.Provider != "" && np.Provider != payload.Provider {
							continue
						}
					}
				}
				return nil, tm, servedBy{}, pauseErr
			}
			f.e.drainRange(ctx, resp)
		case resp.StatusCode/100 == 3 && replayRead:
			// A replayed read's client refuses hops: a link that answers
			// with a redirect instead of our bytes does not stand where
			// it is, and the hop it refused would have received the
			// signed URL as Go's Referer header, token included. Count
			// it with the dead links and take a fresh one (which clears
			// the marker): the just-succeeded wave's spacing bars a
			// reroute, but not the need for another link. An unmarked
			// read's 3xx — a 304, a 300, or a hop without its Location,
			// which Go hands back even to a client that follows — stays
			// on the ordinary lane below: retrying there keeps the
			// transient class instead of escalating a CDN oddity into
			// a missing article.
			f.e.drainRange(ctx, resp)
			f.mu.Lock()
			if gen != f.failedGen {
				f.failedGen = gen
				f.linkFails++
			}
			fails := f.linkFails
			f.mu.Unlock()
			if fails > maxLinkFailures {
				return nil, tm, servedBy{}, fmt.Errorf("debrid: link for %s keeps failing (HTTP %d): %w", f.name(), resp.StatusCode, core.ErrSourceUnavailable)
			}
			if _, _, err := f.link(ctx, true, gen); err != nil {
				return nil, tm, servedBy{}, err
			}
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		default:
			f.e.drainRange(ctx, resp)
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
	}
	f.e.stats.errors.Add(1)
	return nil, timing{}, servedBy{}, fmt.Errorf("debrid: read %s: %w: %v", f.name(), core.ErrSourceUnavailable, lastErr)
}

type readCloser struct {
	io.Reader
	io.Closer
}

type videoRangeKey struct{}

func isVideoRange(resp *http.Response) bool {
	if resp.Request == nil {
		return false
	}
	video, _ := resp.Request.Context().Value(videoRangeKey{}).(bool)
	return video
}

// A short error document can be returned as 200 or even as a 206. Use
// content type and size so small valid byte ranges do not trigger a relink.
func rangeErrorDocument(resp *http.Response) bool {
	ctype, _, _ := strings.Cut(strings.ToLower(resp.Header.Get("Content-Type")), ";")
	return isVideoRange(resp) && resp.ContentLength <= 64<<10 &&
		(strings.HasPrefix(ctype, "text/") || strings.Contains(ctype, "json") || strings.Contains(ctype, "xml"))
}

func expiredRangeResponse(resp *http.Response, start, size int64) bool {
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return true
	case http.StatusOK:
		return start != 0 || resp.ContentLength != size || rangeErrorDocument(resp)
	case http.StatusPartialContent:
		r, ok := parseContentRange(resp.Header.Get("Content-Range"))
		return rangeErrorDocument(resp) || isVideoRange(resp) && ok && r.first >= 0 && r.total > 0 && r.total <= 64<<10 && size > 64<<10
	default:
		return false
	}
}

// shortRangeError is a 206 that starts where asked and ends early, from a
// host or proxy that serves ranges only up to some size.
type shortRangeError struct {
	first, last, end int64
	host             string
}

func (e *shortRangeError) Error() string {
	return fmt.Sprintf("debrid: range %d-%d, asked %d-%d: %v", e.first, e.last, e.first, e.end, core.ErrSourceUnavailable)
}

func (e *shortRangeError) Unwrap() error { return core.ErrSourceUnavailable }

func checkPartialResponse(resp *http.Response, start, end, size int64) error {
	if rangeErrorDocument(resp) {
		return fmt.Errorf("debrid: media host returned a short error response: %w", core.ErrSourceUnavailable)
	}
	if err := checkContentRange(resp.Header.Get("Content-Range"), start, end, size); err != nil {
		return err
	}
	// The Content-Range above is the proof of what the body holds. A host
	// that states more there, such as the whole file's length, is mistaken,
	// and get reads no further than the range.
	if want := min(end, size-1) - start + 1; resp.ContentLength > 0 && resp.ContentLength < want {
		return fmt.Errorf("debrid: partial response is %d bytes, expected %d: %w", resp.ContentLength, want, core.ErrSourceUnavailable)
	}
	return nil
}

var errMissingContentRange = fmt.Errorf("debrid: media host did not confirm the requested range: %w", core.ErrSourceUnavailable)

func checkContentRange(v string, start, end, size int64) error {
	if v == "" {
		if start == 0 {
			return nil // keep compatibility for prefix reads; the reader checks the body length
		}
		return errMissingContentRange
	}
	r, ok := parseContentRange(v)
	if !ok || r.first < 0 {
		return fmt.Errorf("debrid: invalid media range: %w", core.ErrSourceUnavailable)
	}
	return checkMediaInterval(r, start, end, size)
}

func checkMediaInterval(r contentRange, start, end, size int64) error {
	if r.total != 0 && r.total != size {
		return fmt.Errorf("debrid: file is %d bytes, expected %d: %w", r.total, size, core.ErrArticleCorrupt)
	}
	if r.first == start && r.last < min(end, size-1) {
		return &shortRangeError{first: start, last: r.last, end: end}
	}
	if r.first != start || r.last != min(end, size-1) {
		return fmt.Errorf("debrid: range %d-%d, asked %d-%d: %w", r.first, r.last, start, end, core.ErrSourceUnavailable)
	}
	return nil
}

// get issues one range request. Urgent requests are hedged: when the first
// byte has not arrived within the hedge delay, a duplicate request goes out
// on a separate connection pool and the first usable answer wins: a 206 of
// this range or a 200 of exactly this file (size bytes), with a first byte.
// errLinkMoved fails a request whose link moved to another host twice while
// it waited for admission.
var errLinkMoved = fmt.Errorf("debrid: link moved hosts during admission: %w", ErrTransient)

// errLinkExpired stops a request whose short link expired before it was
// sent; rangeGet retries it on a new link. linkExpiredKey carries the check.
var errLinkExpired = fmt.Errorf("debrid: link expired before sending: %w", ErrTransient)

type linkExpiredKey struct{}

// admittedRequest is what a request sends once admitted: its context, URL
// and wire range.
type admittedRequest struct {
	ctx              context.Context
	u                string
	start, end, size int64
}

// All media requests share the configured budget. The separate host gate
// still enforces the CDN's socket limit and its temporary cooldowns.
const mediaBudget = "debrid media"

// admitted, when set, runs once the request holds its connection slot and
// host admission, and returns what to send; its error fails the request.
func (e *Engine) get(ctx context.Context, u string, start, end, size int64, urgent bool, slots chan struct{}, admitted func() (admittedRequest, error)) (*http.Response, timing, error) {
	if err := ctx.Err(); err != nil {
		return nil, timing{}, err
	}
	// Preempt drains before waiting on either per-file or host admission.
	// Holding this registration through header/first-byte acquisition also
	// prevents a newly abandoned background range from starting a drain.
	if gateUrgent(ctx) {
		done := e.gate.beginForeground(dialAddr(u))
		defer done()
	}
	// Count actual requests through body close, including probes and hedges.
	// A speculative duplicate may only use a spare slot; it must never
	// block the primary or exceed the provider's media connection budget.
	tryFileSlot := func() bool {
		select {
		case slots <- struct{}{}:
			return true
		default:
			return false
		}
	}
	// Owned CDN pools also queue on the host gate (add-on links use the
	// SSRF-guarded clients, which the gate does not cover).
	addr := ""
	_, direct := ctx.Value(directKey{}).(Payload)
	if !direct {
		addr = dialAddr(u)
	}
	// The gate keeps calling this after admission. Bind it to the
	// admission context so relinking can replace ctx without racing it.
	priorityFor := func(admissionCtx context.Context) func() bool {
		return func() bool { return gateUrgent(admissionCtx) }
	}
	// Requests of one open file share slots.
	gated := func(ctx context.Context) context.Context {
		return context.WithValue(ctx, gateReadKey{}, gateReadOf(ctx, slots, start))
	}
	var pluginDemand bool
	send := func(c context.Context, hc *http.Client, w *connWatch, host func()) (*http.Response, timing, error) {
		c, stop := context.WithCancel(c)
		done, err := e.admitProviderRequest(c)
		if err != nil {
			stop()
			host()
			<-slots
			return nil, timing{}, err
		}
		var once sync.Once
		release := func() { once.Do(func() { done(); host(); <-slots }) }
		resp, tm, err := e.send(c, hc, u, start, end, w)
		if err != nil {
			stop()
			release()
		} else {
			if resp.StatusCode == http.StatusTooManyRequests && !core.IsUnattendedMedia(c) {
				// The host counts our connections: open fewer for a while,
				// also when this answer loses a hedge race.
				e.reduceHostCap(resp.Request.URL.String())
			}
			body := newStallBody(resp.Body, e.stall, stop, release)
			if p := core.SourceProgressFrom(c); p != nil && p.Received != nil {
				body.received = p.Received
			}
			body.silence, body.media = silenceFrom(c), resp.StatusCode/100 == 2
			if want := min(end, size-1) - start + 1; resp.StatusCode == http.StatusPartialContent && want > 0 && resp.ContentLength > want {
				body.bounded, body.left = true, want
			}
			resp.Body = body
			if pluginDemand && (resp.StatusCode == http.StatusPartialContent ||
				resp.StatusCode == http.StatusOK && start == 0 && resp.ContentLength == size && !rangeErrorDocument(resp)) {
				resp.Body = &pluginFirstByteBody{stallBody: body}
			}
		}
		return resp, tm, err
	}
fileAdmission:
	for !tryFileSlot() {
		var warmReleased <-chan struct{}
		if gateUrgent(ctx) {
			if f, _ := ctx.Value(fileWarmYieldKey{}).(*remoteFile); f != nil {
				warmReleased = f.preemptWarm()
			}
			if stop, ok := e.speedChecks.Load(slots); ok {
				stop.(context.CancelFunc)()
			}
		}
		// Another reader can take the released slot first. Recheck warm
		// admission so a different unjoined range can yield in that case.
		select {
		case slots <- struct{}{}:
			break fileAdmission
		case <-warmReleased:
		case <-ctx.Done():
			return nil, timing{}, ctx.Err()
		}
	}
	preempt, _ := ctx.Value(fetchPreemptKey{}).(context.CancelFunc)
	host, err := e.gate.acquire(gated(ctx), addr, priorityFor(ctx), preempt)
	if err != nil {
		<-slots
		return nil, timing{}, err
	}
	for moved := false; admitted != nil; moved = true {
		if err := ctx.Err(); err != nil {
			host()
			<-slots
			return nil, timing{}, err
		}
		next, err := admitted()
		if err != nil {
			host()
			<-slots
			return nil, timing{}, err
		}
		ctx, u, start, end, size = next.ctx, next.u, next.start, next.end, next.size
		_, direct = ctx.Value(directKey{}).(Payload)
		nextAddr := ""
		if !direct {
			nextAddr = dialAddr(u)
		}
		if nextAddr == addr {
			break
		}
		// The new link stands on another host: admit it there and check it
		// once more. A second move fails this request.
		host()
		if moved {
			<-slots
			return nil, timing{}, errLinkMoved
		}
		addr = nextAddr
		if gateUrgent(ctx) {
			done := e.gate.beginForeground(addr)
			defer done()
		}
		if host, err = e.gate.acquire(gated(ctx), addr, priorityFor(ctx), preempt); err != nil {
			<-slots
			return nil, timing{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		host()
		<-slots
		return nil, timing{}, err
	}
	shared, err := e.mediaGate.acquire(gated(ctx), mediaBudget, priorityFor(ctx), preempt)
	if err != nil {
		host()
		<-slots
		return nil, timing{}, err
	}
	releaseHost := host
	host = func() { releaseHost(); shared() }
	// Bind the first-byte policy after admission, which may replace the link.
	p, _ := ctx.Value(directKey{}).(Payload)
	caller, _ := ctx.Value(pluginReadCallerKey{}).(context.Context)
	started, _ := ctx.Value(pluginBodyStartedKey{}).(bool)
	pluginDemand = p.PluginStream && caller != nil && !started
	// A planned range can be promoted while queued for host admission.
	urgent = urgent || core.IsEncoderWarm(ctx) && gateUrgent(ctx)
	if !urgent || pluginDemand || !gateUrgent(ctx) || e.delay < 0 {
		return send(ctx, e.hc, nil, host)
	}
	type result struct {
		resp   *http.Response
		tm     timing
		err    error
		cancel context.CancelFunc
		hedge  bool
		usable bool
	}
	results := make(chan result, 2)
	var cancels []context.CancelFunc
	launch := func(hc *http.Client, hedge bool, w *connWatch, host func()) {
		rctx, cancel := context.WithCancel(ctx)
		if hedge {
			rctx = context.WithValue(rctx, hedgeDialKey{}, true)
		}
		cancels = append(cancels, cancel)
		go func() {
			resp, tm, err := send(rctx, hc, w, host)
			usable := false
			if err == nil {
				switch resp.StatusCode {
				case http.StatusPartialContent:
					usable = checkPartialResponse(resp, start, end, size) == nil
				case http.StatusOK:
					usable = start == 0 && resp.ContentLength == size && !rangeErrorDocument(resp)
				}
			}
			if usable {
				br := newPeekBody(resp.Body)
				br.onDiscard = func(n int) { e.discardRange(rctx, int64(n)) }
				at := e.now()
				head, perr := br.peek()
				tm.bodyWait = e.now().Sub(at)
				if perr != nil && perr != io.EOF {
					br.Close()
					err, usable = perr, false
				} else if len(head) == 0 {
					// An empty answer is a cut connection, not this range.
					resp.Body.Close()
					err, usable = io.ErrUnexpectedEOF, false
				} else {
					resp.Body = br
				}
			}
			results <- result{resp: resp, tm: tm, err: err, cancel: cancel, hedge: hedge, usable: usable}
		}()
	}
	// The hedge covers a slow first byte on a live connection. While the
	// primary is still dialing or handshaking, a duplicate would only add
	// another handshake to the same slow edge: wait for the primary's
	// connection, then give it the full hedge delay.
	watch := newConnWatch()
	launch(e.hc, false, watch, host)
	timer := time.NewTimer(e.delay)
	defer timer.Stop()
	pending, hedged := 1, false
	var connected <-chan struct{} // set while a hedge waits on the primary's connection
	var firstErr *result
	// An HTTP error that lost the race keeps only its headers, so the caller
	// still sees its status and Retry-After when no leg delivers.
	var held *result
	hold := func(r result) {
		r.cancel()
		r.resp.Body.Close()
		r.resp.Body = http.NoBody
		held = &r
	}
	// A cancelled read returns the cancellation, not the kept answer.
	giveHeld := func() (*http.Response, timing, error) {
		if err := ctx.Err(); err != nil {
			return nil, timing{}, err
		}
		return held.resp, held.tm, nil
	}
	// rank orders HTTP errors for the caller: a throttle answer first, then
	// the dead-link answers that drive a link refresh (a replayed edge's
	// redirect among them).
	rank := func(resp *http.Response) int {
		switch s := resp.StatusCode; {
		case s == http.StatusTooManyRequests || s >= 500 && retryAfter(resp.Header.Get("Retry-After")) > 0:
			return 2
		case expiredRangeResponse(resp, start, size), s/100 == 3 && onReplayEdge(ctx):
			return 1
		case s == http.StatusPartialContent || s == http.StatusRequestedRangeNotSatisfiable:
			// Prefer a retryable status over an unusable range.
			return -1
		}
		return 0
	}
	var warmReleased <-chan struct{}
	tryHedge := func() {
		if hedged || warmReleased != nil {
			return
		}
		if ctx.Err() != nil || !e.limit.hedgeAllowed(dialAddr(u)) {
			hedged = true
			return
		}
		if !tryFileSlot() {
			if f, _ := ctx.Value(fileWarmYieldKey{}).(*remoteFile); f != nil && gateUrgent(ctx) {
				warmReleased = f.preemptWarm()
			}
			hedged = warmReleased == nil
			return
		}
		hedged = true
		hedgeHost, ok := e.gate.tryAcquire(addr)
		if !ok {
			<-slots
			return
		}
		hedgeShared, ok := e.mediaGate.tryAcquire(mediaBudget)
		if !ok {
			hedgeHost()
			<-slots
			return
		}
		e.stats.hedges.Add(1)
		launch(e.hedge, true, nil, func() { hedgeHost(); hedgeShared() })
		pending++
	}
	cleanup := func(n int) {
		go func() {
			for ; n > 0; n-- {
				l := <-results
				if l.err == nil {
					l.resp.Body.Close()
				}
				l.cancel()
			}
		}()
	}
	for pending > 0 || warmReleased != nil {
		select {
		case <-warmReleased:
			warmReleased = nil
			tryHedge()
		case r := <-results:
			pending--
			if err := ctx.Err(); err != nil {
				for _, cancel := range cancels {
					cancel()
				}
				if r.err == nil {
					r.resp.Body.Close()
				}
				if pending > 0 {
					cleanup(pending)
				}
				return nil, timing{}, err
			}
			if r.err == nil && !r.usable && hedged {
				if pending > 0 {
					// The other leg may still deliver: wait for it.
					hold(r)
					continue
				}
				if held != nil && rank(held.resp) > rank(r.resp) {
					r.cancel()
					r.resp.Body.Close()
					return giveHeld()
				}
			}
			if r.err == nil {
				// Cancel the loser now, not after its stalled body returns.
				for i, cancel := range cancels {
					if (i == 1) != r.hedge {
						cancel()
					}
				}
				if pending > 0 {
					cleanup(pending)
				}
				if r.hedge && r.usable {
					e.stats.hedgeWins.Add(1)
				}
				r.resp.Body = cancelOnClose{ReadCloser: r.resp.Body, cancel: r.cancel}
				return r.resp, r.tm, nil
			}
			r.cancel()
			var hostThrottle *torBoxHostThrottle
			hostPaused := errors.As(r.err, &hostThrottle)
			if firstErr == nil || hostPaused || errors.Is(r.err, ErrProviderMediaRefused) {
				firstErr = &r
			}
			if hostPaused {
				warmReleased = nil // respect Retry-After even while waiting for a slot
				hedged = true
			} else {
				tryHedge()
			}
		case <-timer.C:
			if hedged {
				break
			}
			if watch.connecting() {
				connected = watch.ready
				break
			}
			tryHedge()
		case <-connected:
			connected = nil
			if !hedged {
				timer.Reset(e.delay)
			}
		case <-ctx.Done():
			for _, cancel := range cancels {
				cancel()
			}
			cleanup(pending)
			return nil, timing{}, ctx.Err()
		}
	}
	if held != nil {
		return giveHeld()
	}
	return nil, firstErr.tm, firstErr.err
}

// stallBody ends a response whose body delivers no bytes for d by
// cancelling its request, so a stalled CDN connection fails like a dropped
// one (and is resumed) instead of blocking its reader forever. Close also
// returns the request's connection slot. Close may run concurrently with
// Read, so the timer is created up front and only touched through its
// (concurrency-safe) methods.
type stallBody struct {
	rc       io.ReadCloser
	stop     context.CancelFunc
	release  func()
	d        time.Duration
	timer    *time.Timer // nil when d <= 0
	fired    atomic.Bool
	received func(int)
	silence  *silenceClock
	media    bool // and no page that explains an error
	ended    sync.Once
	// bounded marks a range whose answer claims more bytes than were asked
	// for: left of them remain to be read, and no more are.
	bounded bool
	left    int64
}

func newStallBody(rc io.ReadCloser, d time.Duration, stop context.CancelFunc, release func()) *stallBody {
	b := &stallBody{rc: rc, stop: stop, release: release, d: d}
	if d > 0 {
		b.timer = time.AfterFunc(d, func() { b.fired.Store(true); b.stop() })
		b.timer.Stop()
	}
	return b
}

func (b *stallBody) Read(p []byte) (int, error) {
	if b.bounded {
		if b.left <= 0 {
			return 0, io.EOF
		}
		p = p[:min(int64(len(p)), b.left)]
	}
	if b.timer != nil {
		b.timer.Reset(b.d)
	}
	n, err := b.rc.Read(p)
	b.left -= int64(n)
	if b.timer != nil {
		b.timer.Stop()
	}
	if n > 0 && b.received != nil {
		b.received(n)
	}
	if n > 0 {
		b.silence.gave(time.Now(), b.media)
	}
	if err != nil && b.fired.Load() {
		err = errBodyStalled
	}
	return n, err
}

func (b *stallBody) Close() error {
	if b.timer != nil {
		b.timer.Stop()
	}
	if b.bounded {
		// The connection still claims bytes nobody will read. Ending the
		// request first keeps Close from draining or pooling it.
		b.stop()
	}
	err := b.rc.Close()
	b.stop()
	b.release()
	b.ended.Do(func() { b.silence.done(time.Now(), b.fired.Load()) })
	return err
}

// pluginFirstByteBody gives the first read its own timer. Once a byte
// arrives, later reads use the ordinary stall watchdog.
type pluginFirstByteBody struct {
	*stallBody

	mu      sync.Mutex // serializes expiry with first-byte arrival and Close
	timer   *time.Timer
	done    bool
	expired bool
}

func (b *pluginFirstByteBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	b.mu.Lock()
	if b.done {
		b.mu.Unlock()
		return b.stallBody.Read(p)
	}
	if b.timer == nil {
		b.timer = time.AfterFunc(pluginFirstByteWait, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if !b.done {
				b.expired = true
				b.stop()
			}
		})
	}
	b.mu.Unlock()

	n, err := b.rc.Read(p)
	if n > 0 && b.received != nil {
		b.received(n)
	}
	if n > 0 {
		b.silence.gave(time.Now(), b.media)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > 0 || err != nil || b.expired {
		b.done = true
		b.timer.Stop()
	}
	if b.expired {
		return 0, errFirstByteStalled
	}
	return n, err
}

func (b *pluginFirstByteBody) Close() error {
	b.mu.Lock()
	b.done = true
	if b.timer != nil {
		b.timer.Stop()
	}
	b.mu.Unlock()
	return b.stallBody.Close()
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// peekBody buffers the first byte of a response body.
type peekBody struct {
	rc        io.ReadCloser
	head      []byte
	err       error
	onDiscard func(int)
	closeOnce sync.Once
}

func newPeekBody(rc io.ReadCloser) *peekBody { return &peekBody{rc: rc} }

func (p *peekBody) peek() ([]byte, error) {
	if p.head == nil && p.err == nil {
		b := make([]byte, 1)
		n, err := p.rc.Read(b)
		for n == 0 && err == nil {
			n, err = p.rc.Read(b)
		}
		p.head, p.err = b[:n], err
	}
	return p.head, p.err
}

func (p *peekBody) Read(b []byte) (int, error) {
	if len(p.head) > 0 {
		n := copy(b, p.head)
		p.head = p.head[n:]
		return n, nil
	}
	if p.err != nil {
		return 0, p.err
	}
	return p.rc.Read(b)
}

func (p *peekBody) Close() error {
	p.closeOnce.Do(func() {
		if p.onDiscard != nil && len(p.head) > 0 {
			p.onDiscard(len(p.head))
		}
	})
	return p.rc.Close()
}

// connWatch reports whether a request is still setting up its connection
// (DNS, dial, TLS) or has one it can send on.
type connWatch struct {
	dialing atomic.Bool
	ready   chan struct{} // closed once the request has a connection
	once    sync.Once
}

func newConnWatch() *connWatch { return &connWatch{ready: make(chan struct{})} }

func (w *connWatch) setDialing() { w.dialing.Store(true) }
func (w *connWatch) gotConn()    { w.once.Do(func() { close(w.ready) }) }

// connecting is true while a dial or handshake is under way. A transport
// that reports no connection events (tests' fake round trippers) never is.
func (w *connWatch) connecting() bool {
	select {
	case <-w.ready:
		return false
	default:
		return w.dialing.Load()
	}
}

// reduceHostCap lowers the connection cap for raw's host for a cooldown
// after it reset a connection or answered 429.
func (e *Engine) reduceHostCap(raw string) {
	if e.limit != nil {
		e.limit.reduce(dialAddr(raw))
	}
}

// providerMediaContext grants the current configured provider endpoint. A
// returned media URL can use this grant only at that exact origin.
func (e *Engine) providerMediaContext(ctx context.Context, provider, target string) context.Context {
	route := mediaRoute{provider, provider}
	var key string
	if e.svc != nil {
		if entry := e.svc.entryByID(provider); entry != nil {
			cfg := entry.config()
			route = configuredMediaRoute(cfg)
			ctx = withMediaOrigin(ctx, cfg.BaseURL, target)
			key = cfg.APIKey
		}
	}
	ctx = context.WithValue(ctx, providerMediaCredentialKey{}, key)
	return context.WithValue(ctx, providerMediaKey{}, route)
}

func withMediaOrigin(ctx context.Context, configured, target string) context.Context {
	if safefetch.SameOrigin(configured, target) {
		return safefetch.WithTrustedOrigin(ctx, configured)
	}
	return ctx
}

func (e *Engine) send(ctx context.Context, hc *http.Client, u string, start, end int64, w *connWatch) (*http.Response, timing, error) {
	if err := core.SpendBackground(ctx, "bytes", "debrid", max(1, end-start+1)); err != nil {
		return nil, timing{}, err
	}
	var began time.Time
	var connStart, connect, ttfb, gotConn atomic.Int64
	reused := false
	dialing := func() {
		if w != nil {
			w.setDialing()
		}
	}
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			noteCapReadStarted(ctx)
			gotConn.Store(int64(time.Since(began)))
			reused = info.Reused
			if w != nil {
				w.gotConn()
			}
		},
		DNSStart:          func(httptrace.DNSStartInfo) { dialing() },
		TLSHandshakeStart: dialing,
		ConnectStart: func(string, string) {
			dialing()
			connStart.CompareAndSwap(0, int64(time.Since(began)))
		},
		ConnectDone: func(_, _ string, err error) {
			if err == nil {
				connect.Store(int64(time.Since(began)) - connStart.Load())
			}
		},
		TLSHandshakeDone: func(tls.ConnectionState, error) {
			connect.Store(int64(time.Since(began)) - connStart.Load())
		},
		GotFirstResponseByte: func() { ttfb.Store(int64(time.Since(began))) },
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, u, nil)
	if err != nil {
		return nil, timing{}, fmt.Errorf("debrid: bad media URL: %w", core.ErrSourceUnavailable)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	req.Header.Set("User-Agent", httpclient.UserAgent())
	if p, ok := ctx.Value(directKey{}).(Payload); ok {
		// Addon links go through the SSRF guard, never the CDN pools.
		e.svc.direct.init()
		if hc == e.hedge {
			hc = e.svc.direct.hedge
		} else {
			hc = e.svc.direct.primary
		}
		req = prepareDirect(req, p)
	}
	if onReplayEdge(ctx) { // the link rides a remembered edge: no hops
		if hc == e.hc {
			hc = e.hcReplay
		} else if hc == e.hedge { // hedged attempts refuse the redirect too
			hc = e.hedgeReplay
		}
	}
	host := req.URL.Host
	route, _ := ctx.Value(providerMediaKey{}).(mediaRoute)
	if err := e.providerRefusal(route); err != nil {
		return nil, timing{}, err
	}
	if err := e.backoff.wait(ctx, host); err != nil {
		return nil, timing{}, err
	}
	if expired, ok := ctx.Value(linkExpiredKey{}).(func() bool); ok && expired() {
		return nil, timing{}, errLinkExpired
	}
	began = time.Now()
	var resp *http.Response
	silence := silenceFrom(ctx)
	if p, ok := ctx.Value(directKey{}).(Payload); ok {
		silence.asked(began, true)
		resp, err = e.svc.directRequest(hc, req, p)
	} else {
		silence.asked(began, false)
		resp, err = e.doMediaRequest(hc, req)
	}
	switch {
	case err != nil:
		silence.done(time.Now(), timedOut(err)) // the body does it otherwise
	case resp.StatusCode/100 != 2:
		silence.heard(time.Now())
	}
	var hostThrottle *torBoxHostThrottle
	if errors.As(err, &hostThrottle) {
		return nil, timing{}, hostThrottle
	}
	if errors.Is(err, errSpeedDialBusy) || errors.Is(err, ErrProviderMediaRefused) || errors.Is(err, errLinkExpired) {
		return nil, timing{}, err
	}
	switch {
	case err == nil:
		noteCapReadStarted(ctx) // transports without httptrace still bound the initial read
		e.backoff.success(host)
	case ctx.Err() == nil:
		// A connect, TLS or transport failure, not a cancelled request
		// (hedge losers and seeks cancel theirs).
		e.backoff.failure(host, began)
		if isConnReset(err) || isConnRefused(err) {
			e.reduceHostCap(u)
		}
	}
	tm := timing{connect: time.Duration(connect.Load()), ttfb: time.Duration(ttfb.Load())}
	if at := gotConn.Load(); at > 0 {
		tm.headerWait = tm.ttfb - time.Duration(at)
	}
	if took := time.Since(began); took > time.Second {
		// A slow first byte stalls ffmpeg at a start or seek; say whether
		// the time went to waiting for a connection, dialing or the CDN.
		e.log.Info("slow media response", "took", took, "connWait", time.Duration(gotConn.Load())-tm.connect,
			"connect", tm.connect, "ttfb", tm.ttfb, "reused", reused, "bytes", end-start+1, "err", err != nil)
	}
	if err != nil {
		if errors.Is(err, core.ErrStreamLimit) {
			return nil, tm, err
		}
		// Keep the sanitized cause available for socket error classification.
		cause := sanitize(err)
		key, _ := ctx.Value(providerMediaCredentialKey{}).(string)
		scrubProviderError(ctx, &cause, key)
		return nil, tm, fmt.Errorf("debrid: media request: %w: %w", core.ErrSourceUnavailable, cause)
	}
	return resp, tm, nil
}

// ---------------------------------------------------------------------------
// MediaSource.

// httpSource is one open handle on a debrid file. It implements
// core.MediaSource plus the context-aware read variants the playback layer
// type-asserts (ReadAtContext, ReadAtPrefetchContext, ReadMetadataAtContext).
type httpSource struct {
	tailPrefetchDeferred bool
	f                    *remoteFile
	speedAccount         *entry
	speedSample          sync.Once

	mu        sync.Mutex
	slowNoted time.Time       // see noteSlowFilm
	last      int64           // last block a live read touched
	priority  func() bool     // source-open role, including a promotable warm-up
	addFrom   context.Context // source-open request: add permission for readers without a request context
	ctx       context.Context
	cancel    context.CancelFunc
	raCtx     context.Context
	raCancel  context.CancelFunc
	closed    bool
	paused    bool          // viewer paused: cancels speculative read-ahead until play
	playing   bool          // counted in f.playback until Close
	sustain   sourceSustain // guarded by mu; metered only by foreground reads
	own       *ownBlocks
}

// SetPlaybackDuration implements core.PlaybackDurationSetter using the duration
// playback already obtained from its probe or remembered media descriptor.
// It adds no work until a foreground reader asks for read-ahead.
func (s *httpSource) SetPlaybackDuration(d time.Duration) {
	if d > 0 {
		s.SetPlaybackRate(int64(float64(s.f.size) / d.Seconds()))
	}
}

// Multiple handles can be reading this file. A duration-only hint must not
// overwrite the peak already observed by another handle.
func (s *httpSource) SetPlaybackRate(bytesPerSecond int64) {
	for current := s.f.bitrateFloor.Load(); bytesPerSecond > current; current = s.f.bitrateFloor.Load() {
		if s.f.bitrateFloor.CompareAndSwap(current, bytesPerSecond) {
			return
		}
	}
}

var _ core.PlaybackDurationSetter = (*httpSource)(nil)
var _ core.PlaybackRateSetter = (*httpSource)(nil)

// SetPlaybackPaused cancels in-flight speculative HTTP read-ahead ranges while
// the viewer is paused and resumes read-ahead once playback resumes.
func (s *httpSource) SetPlaybackPaused(paused bool) {
	s.mu.Lock()
	if s.closed || s.paused == paused {
		s.mu.Unlock()
		return
	}
	s.paused = paused
	if paused {
		if s.raCancel != nil {
			s.raCancel()
		}
		epochParent := s.ctx
		if epochParent == nil && s.f != nil {
			epochParent = s.f.ctx
		}
		if epochParent != nil {
			s.raCtx, s.raCancel = newSeekEpoch(epochParent)
		}
		s.mu.Unlock()
		return
	}
	epoch, caller, last := s.raCtx, s.ctx, s.last
	s.mu.Unlock()
	if caller != nil && epoch != nil && last >= 0 && s.f != nil {
		s.readAhead(caller, epoch, last)
	}
}

// ReleasePausedBuffers stops speculative read-ahead and drops buffered memory
// blocks once an idle paused session transitions to away.
func (s *httpSource) ReleasePausedBuffers() {
	s.SetPlaybackPaused(true)
	if s.f == nil || s.f.playback.Load() > 1 {
		return
	}
	s.f.bmu.Lock()
	s.f.trimMemoryLocked(0)
	s.f.bmu.Unlock()
}

func (s *httpSource) MediaCapWaitKnown() bool { p, _ := s.f.payload(); return !p.IsDirect() }

// AddonResumePayload returns the current verified target and a notification
// for the next change. Other sources do not need to rewrite their payload.
func (s *httpSource) AddonResumePayload() (Payload, <-chan struct{}) {
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.pl.hasAddonLink() {
		return Payload{}, nil
	}
	if f.addonChanged == nil {
		f.addonChanged = make(chan struct{})
	}
	if f.pl.directUnresolved || f.expiredGen == f.gen {
		return Payload{}, f.addonChanged
	}
	return f.pl, f.addonChanged
}

func (f *remoteFile) notifyAddonTargetLocked() {
	if f.addonChanged != nil {
		close(f.addonChanged)
		f.addonChanged = nil
	}
}

func (s *httpSource) Size() int64 { return s.f.size }

// PlaybackFilename retains the original path until the display filter
// can reject locators before extracting the basename.
func (s *httpSource) PlaybackFilename() string {
	p, _ := s.f.payload()
	return p.Path
}

// StartDeferredTailPrefetch is called once the selected generation has its
// container facts. Foreground metadata therefore reaches the host cap first.
func (s *httpSource) StartDeferredTailPrefetch() {
	if s.tailPrefetchDeferred {
		s.f.e.startTailPrefetch(s.ctx, s.f)
	}
}

func (s *httpSource) Name() string      { p, _ := s.f.payload(); return p.Name() }
func (s *httpSource) ReleaseID() string { return s.f.id }

// BufferedAhead reports contiguous downloaded blocks after the last read.
func (s *httpSource) BufferedAhead() int64 {
	s.mu.Lock()
	last := s.last
	s.mu.Unlock()
	if last < 0 {
		return 0
	}
	f := s.f
	// This can run to the end of a film that is wholly in the cache. After a
	// start the cache checks every block on disk once, so ask only its index,
	// and let reads take the lock between two blocks.
	index, _ := f.e.cache.(interface{ Listed(string, int) bool })
	known := func(idx int64) bool {
		f.bmu.Lock()
		have := f.inMemoryLocked(idx) || index == nil && f.stored[idx]
		f.bmu.Unlock()
		return have || index != nil && index.Listed(f.id, f.segment(idx))
	}
	idx := last + 1
	for idx < f.nblocks && known(idx) {
		idx++
	}
	return int64(idx-last-1) * f.e.block
}

func payloadOrigin(p Payload) string {
	if p.DisplayOrigin != "" {
		return p.DisplayOrigin
	}
	if p.IsDirect() {
		return "HTTP"
	}
	if label, ok := kindLabel(p.Kind); ok {
		return label
	}
	if p.Kind != "" {
		return p.Kind
	}
	return "Debrid"
}

// Origin implements core.OriginSource with the debrid service's name.
func (s *httpSource) Origin() string {
	p, _ := s.f.payload()
	return payloadOrigin(p)
}

// RetryDirectPlay keeps the file representation stable across a temporary CDN
// failure: native clients retry the same Range URL without a new decision.
func (s *httpSource) RetryDirectPlay() bool {
	if s == nil || s.f == nil {
		return true
	}
	_, _, expired := s.f.linkSnapshot()
	return !expired && !s.f.isRateLimited()
}

// near reports a block at the last read or just after it. The caller holds mu.
func (s *httpSource) near(block int64) bool {
	return s.last >= 0 && block >= s.last && block <= s.last+2
}

// StopFetching retires this handle's provider work while keeping the file
// open for a reader that has yet to return from the disk.
func (s *httpSource) StopFetching() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopFetchingLocked()
}

func (s *httpSource) stopFetchingLocked() {
	if s.raCancel != nil {
		s.raCancel()
	}
	if s.cancel != nil {
		s.cancel()
	}
	if s.playing {
		s.playing = false
		s.f.playback.Add(-1)
	}
}

func (s *httpSource) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	var runs *seekRuns
	if s.raCtx != nil {
		runs, _ = s.raCtx.Value(seekRunsKey{}).(*seekRuns)
	}
	s.stopFetchingLocked()
	s.mu.Unlock()
	runs.wait()
	s.f.e.releaseFile(s.f)
	return nil
}

func (s *httpSource) ReadAt(p []byte, off int64) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), readAtDefaultBudget)
	defer cancel()
	if s.priority != nil {
		ctx = context.WithValue(ctx, readPriorityKey{}, s.priority)
	}
	if s.addFrom != nil {
		ctx = context.WithValue(ctx, inheritedAddPermissionKey{}, s.addFrom)
	}
	return s.read(ctx, p, off, fetchUrgent, true)
}

func (s *httpSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if core.IsSubtitleRead(ctx) {
		return s.ReadAtPrefetchContext(ctx, p, off)
	}
	if core.IsPlaybackProbe(ctx) {
		return s.ReadMetadataAtContext(ctx, p, off)
	}
	if isAnalysisRead(ctx) {
		return s.ReadAtAnalysisContext(ctx, p, off)
	}
	return s.read(ctx, p, off, fetchUrgent, true)
}

type concurrentRangeKey struct{}

func (s *httpSource) ReadAtConcurrentContext(ctx context.Context, p []byte, off int64) (int, error) {
	return s.ReadAtContext(context.WithValue(ctx, concurrentRangeKey{}, true), p, off)
}

// ReadAtPrefetchContext reads at background priority without read-ahead.
func (s *httpSource) ReadAtPrefetchContext(ctx context.Context, p []byte, off int64) (int, error) {
	return s.read(ctx, p, off, fetchPrefetch, false)
}

// ReadMetadataAtContext serves container-index reads: urgent, but they jump
// around the file, so they neither count as seeks nor trigger read-ahead.
func (s *httpSource) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if core.IsWarmExtras(ctx) || core.IsSubtitleRead(ctx) {
		return s.ReadAtPrefetchContext(ctx, p, off)
	}
	if isAnalysisRead(ctx) {
		return s.ReadAtAnalysisContext(ctx, p, off)
	}
	// Probe ranges own only the blocks they ask for. Do not leave their
	// response bodies holding connections after the probe has its bytes.
	epoch, cancel := newSeekEpoch(ctx)
	defer func() {
		cancel()
		runs, _ := epoch.Value(seekRunsKey{}).(*seekRuns)
		runs.wait()
	}()
	return s.read(epoch, p, off, fetchMetadata, false)
}

func (s *httpSource) read(ctx context.Context, p []byte, off int64, mode fetchMode, live bool) (int, error) {
	if mode == fetchPrefetch && core.IsEncoderWarm(ctx) && cap(s.f.conns) == 1 {
		// With one configured connection, leave it available for demand.
		return 0, errRunCancelled
	}
	if s.ctx != nil && s.ctx.Err() != nil {
		return 0, errors.New("debrid: read on closed source")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	f := s.f
	if measurement := core.MediaCapWaitFrom(ctx); measurement != nil && s.MediaCapWaitKnown() && measurement.BeginRead() {
		ctx = context.WithValue(ctx, capResponseKey{}, &capResponseRead{measurement: measurement, began: time.Now()})
	}
	if core.SourceReadOrigin(ctx).Component == "" {
		ctx = core.WithReadOrigin(ctx, "debrid.source", mode.String())
	}
	// A response reads its range in many small calls. Its producer lasts as
	// long as the response, not one call: a run cancelled between two calls
	// drops its connection, and the next call has to dial again.
	if live && s.own != nil {
		ctx = context.WithValue(ctx, ownBlocksKey{}, s.own)
	}
	responseCtx := ctx
	if s.ctx != nil {
		readCtx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(s.ctx, cancel)
		defer stop()
		defer cancel()
		ctx = context.WithValue(readCtx, runSourceKey{}, s.ctx)
		responseCtx = context.WithValue(responseCtx, runSourceKey{}, s.ctx)
	}
	if core.IsWarmExtras(ctx) {
		mode, live = fetchPrefetch, false
	}
	if live && !core.IsSpeculative(ctx) && !isAnalysisRead(ctx) && f.e.svc != nil {
		payload, _ := f.payload()
		f.e.svc.noteAnalysisLive(payload.Provider)
	}
	if off < 0 {
		return 0, fmt.Errorf("debrid: negative offset")
	}
	if off >= f.size {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	end := min(off+int64(len(p)), f.size)
	first, lastBlock := off/f.e.block, (end-1)/f.e.block
	maxRun, _, fixedAhead := f.e.tuning()
	// Blocks are published as their bytes arrive, so a long run costs no
	// first-byte latency. Debrid CDNs rate-limit requests, not bytes: one
	// request that covers what the reader will want next beats a ramp of
	// small ones (TorBox answers bursts with a five-minute 429).
	runLen := min(maxRun, freshRunBlocks)
	if !live {
		runLen = min(maxRun, max(1, lastBlock-first+1))
		if core.IsAwaitedTextRun(ctx) {
			// The text of a few seconds lies among half a minute of the film. Asked for in
			// the pieces it is read in, it would stand in the queue twenty times, and
			// each time takes a turn from the picture. The rest ends with the response.
			runLen = awaitedTextRuns * maxRun
			if f.e.passThrough() {
				// Nothing holds the run back to its reader. Without a disk cache it waits
				// for him in memory, apart from the picture's.
				runLen = min(maxRun, awaitedTextMemory)
			}
		}
	}
	var liveRun, meterEpoch context.Context
	var firstFlight *blockFlight
	var refillAfterFirst bool
	var sideRead bool
	switch {
	case mode == fetchMetadata:
		liveRun = ctx
	case !live && core.IsAwaitedTextRun(ctx):
		liveRun = responseCtx // one request for all the pieces of this response
	}
	n := 0
	foreground := live && callerUrgent(ctx) && !core.IsPlaybackProbe(ctx) && !core.IsSpeculative(ctx)
	direct := core.DirectSeekReadFrom(ctx)
	parallel, _ := ctx.Value(directRangeKey{}).(*directRange)
	retain := foreground && f.e.passThrough()
	if foreground {
		if !core.DownloadRange(ctx) {
			s.noteSlowFilm()
		}
		s.beginConsumption(f.e.now())
		defer func() {
			s.recordConsumption(n, off, meterEpoch)
			if n > 0 && s.speedAccount != nil && !core.IsSpeculative(ctx) {
				s.speedSample.Do(func() {
					payload, _ := f.payload()
					s.speedAccount.rememberSpeedSample(f.e.now(), f.id, payload)
				})
			}
		}()
	}
	if live {
		s.mu.Lock()
		near, last := s.near(first), s.last
		s.mu.Unlock()
		// The disk is asked without the source's lock: the list of running
		// films needs it as well.
		joined := !near && s.joined(last, first)
		s.own.add(first, lastBlock+1)
		s.mu.Lock()
		// StopFetching may have retired this handle during the disk check.
		if s.closed || s.ctx != nil && s.ctx.Err() != nil {
			s.mu.Unlock()
			return 0, errors.New("debrid: read on closed source")
		}
		if !s.playing && callerUrgent(ctx) {
			s.playing = true
			f.playback.Add(1)
		}
		// A short forward skip onto blocks read-ahead already holds or is
		// fetching keeps those runs; anything else is a seek.
		sequential := s.near(first)
		if !sequential {
			// Overlapping forward HTTP requests may arrive out of order.
			// A cached or in-flight block needs no new seek connection,
			// including when it is just behind the latest request.
			f.bmu.Lock()
			fl := f.flights[first]
			f.bmu.Unlock()
			sequential = joined && (fl == nil || fl.stopBatch == nil)
		}
		// A disjoint head/tail probe can arrive between the player's seek
		// ranges or during loopback container inspection. Keep its producer
		// independent of the playhead epoch so sequential read-ahead survives
		// and the playhead position is not clobbered.
		if s.last >= 0 && (first < s.last-2 || first > s.last+2) {
			if direct.Span != nil {
				sideRead = direct.Length > 0 && direct.Length <= 2<<20 &&
					f.pinnedBlock(first) && f.pinnedBlock(lastBlock)
			} else {
				sideRead = end-off <= 2<<20 && f.sideReadTarget(first, lastBlock, s.last)
			}
		}
		backward := s.last >= 0 && first < s.last
		// The first live read also needs the handover from preparation.
		seek := !sideRead && (s.last < 0 || !sequential)
		warmSeek := seek && s.last >= 0 && retain && direct.Span != nil
		var oldRuns *seekRuns
		seekEnded := false
		if seek {
			oldRuns, _ = s.raCtx.Value(seekRunsKey{}).(*seekRuns)
			s.sustain.playhead = off
			s.sustain.sequentialBytes = 0
			s.raCancel()
			epochParent := s.ctx
			if epochParent == nil {
				epochParent = f.ctx
			}
			s.raCtx, s.raCancel = newSeekEpoch(epochParent)
			f.beginUrgentSeek()
			defer func() {
				if !seekEnded {
					f.endUrgentSeek()
				}
			}()
		}
		if sequential {
			runLen = min(maxRun, 4)
		}
		if sideRead {
			runLen = min(maxRun, max(1, lastBlock-first+1))
		}
		if s.paused {
			runLen = min(maxRun, max(1, lastBlock-first+1))
		}
		pausedNow := s.paused
		consumption := s.sustain.rate
		if !sideRead {
			if !seek && (first < s.last-2 || first > s.last+2) {
				s.sustain.sequentialBytes = 0
			}
			s.last = lastBlock
		}
		// Encoder range bytes belong to their active request. A concurrent
		// Matroska header/tail/seek range may retire the source's speculative
		// epoch, but cannot cancel another live HTTP response's producer.
		// Request cancellation still retires the urgent run; joined readers
		// retry an abandoned flight under their own request context.
		liveRun = s.raCtx
		if !sideRead {
			meterEpoch = s.raCtx
		}
		if concurrent, _ := ctx.Value(concurrentRangeKey{}).(bool); concurrent {
			liveRun = responseCtx
		} else if sideRead {
			liveRun = ctx
		}
		s.mu.Unlock()
		if seek {
			// Retired foreground ranges abort and background drains yield.
			// Await their body close and slot release here,
			// before the new foreground GET enters host admission.
			oldRuns.wait()
			f.endUrgentSeek()
			seekEnded = true
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		if mode == fetchUrgent && foreground {
			if payload, _ := f.payload(); payload.PluginStream {
				liveRun = context.WithValue(liveRun, pluginReadCallerKey{}, ctx)
			}
		}

		// Every client range registers foreground demand before speculation,
		// including the first head range and overlapping startup ranges.
		present, fl := f.lookup(first)
		if foreground && (seek || sideRead) && fl != nil && fl.stopBatch != nil && fl.reserve == nil && fl.behind(first) && !f.isRateLimited() {
			f.bmu.Lock()
			f.retireBatchLocked(fl)
			f.bmu.Unlock()
			present, fl = f.lookup(first)
		}
		demandBlocks := min(maxRun, max(runLen, lastBlock-first+1))
		if parallel != nil && foreground && !sideRead {
			lowWater := int64(0)
			if fixedAhead >= 0 && !pausedNow {
				lowWater = refillLowWater(max(consumption, float64(f.bitrateFloor.Load())))
			}
			parallel.fill(f, withAccountSample(inheritReadPriority(liveRun, ctx), ctx), first, maxRun, lowWater)
			fl = parallel.flights[first]
		} else if !present {
			runCtx, release := liveRun, context.CancelFunc(nil)
			if seek && foreground && !warmSeek && !pausedNow {
				if span := s.seekSpan(maxRun); span > demandBlocks {
					runCtx = context.WithValue(runCtx, spanFallbackKey{}, demandBlocks)
					demandBlocks = span
					if liveRun != meterEpoch {
						// The span is this position's refill as much as this
						// response's producer: it runs while the response is
						// open or the seek is current, so neither a short
						// first range nor a concurrent range elsewhere ends it.
						// It ends at the next seek or when the stream closes,
						// as read-ahead does.
						runCtx, release = whileEither(runCtx, meterEpoch)
						runCtx = context.WithValue(runCtx, runDoneKey{}, release)
					}
				}
			}
			var started bool
			fl, started = f.startRun(withAccountSample(inheritReadPriority(runCtx, ctx), ctx), first,
				demandBlocks, mode, false)
			if !started && release != nil {
				release()
			}
		}
		firstFlight = fl
		if fl != nil && fl.demand != nil && callerUrgent(ctx) {
			f.promoteDemand(fl)
		}
		warmed := parallel == nil && warmSeek && !present && f.warmSeekNeighbours(inheritReadPriority(meterEpoch, ctx), first, demandBlocks, backward, direct.Span)
		// The seek burst already uses this read's speculative budget. The
		// next range tops up ordinary read-ahead after it has landed.
		if parallel == nil && !sideRead && !warmed {
			// Let the new playhead get its first block before starting a
			// large refill. Keep the existing startup ramp on unknown edges.
			refillAfterFirst = seek && direct.Length == 0 && f.readAheadSpan(maxRun) > min(maxRun, freshRunBlocks)
			if !refillAfterFirst {
				s.readAhead(ctx, meterEpoch, lastBlock)
			}
		}
	}
	for idx := first; idx <= lastBlock; idx++ {
		var initial *blockFlight
		if idx == first {
			initial = firstFlight
		}
		if parallel != nil && foreground {
			if flight := parallel.flights[idx]; flight != nil {
				initial = flight
			}
			if off+int64(len(p)) >= (idx+1)*f.e.block {
				delete(parallel.flights, idx)
			}
		}
		blockRun := min(maxRun, max(runLen, lastBlock-idx+1))
		if !live && core.IsAwaitedTextRun(ctx) {
			blockRun = runLen
		} else if !live || sideRead {
			blockRun = min(maxRun, lastBlock-idx+1)
		}
		data, err := f.block(ctx, idx, mode, blockRun, liveRun, initial)
		if err != nil {
			return n, err
		}
		// A proactive run can publish into memory before block examines it. Keep
		// its admission measurement even when that lookup has become a cache hit.
		if idx == first && firstFlight != nil {
			if read, _ := ctx.Value(capResponseKey{}).(*capResponseRead); read != nil {
				read.measurement.FirstUpstream(firstFlight.capWait.since(read.began))
			}
		}
		from := int64(0)
		if idx == first {
			from = off - idx*f.e.block
		}
		n += copy(p[n:], data[from:])
		if idx == first && refillAfterFirst {
			s.readAhead(ctx, meterEpoch, lastBlock)
		}
		if retain {
			s.rememberDelivery(idx, data)
		}
	}
	// Cached deliveries must keep a degraded route exploring too: a fully
	// buffered reader may otherwise never complete another network fetch.
	if n > 0 && live && !core.IsUnattendedMedia(ctx) && !core.IsSpeculative(ctx) && !isAnalysisRead(ctx) {
		if parallel != nil && foreground && !sideRead && lastBlock+1 == parallel.end {
			s.readAhead(ctx, meterEpoch, lastBlock)
		}
		f.kickDiscovery(s.ctx)
	}
	if int64(n) < int64(len(p)) {
		return n, io.EOF
	}
	return n, nil
}

// spanFallbackKey marks a span run with the length, in blocks, of the
// request it would make without the span: a seek's ordinary first request,
// or read-ahead's largest range request.
type spanFallbackKey struct{}

// runDoneKey carries a function startRun calls when the run it starts ends.
type runDoneKey struct{}

// runSourceKey ties provider work to the source that started it. Retirement
// ends the work even when a response or a reader still holds the source.
type runSourceKey struct{}

// whileEither returns a context with a's values that ends once both a and b
// have ended, and a function that ends it early.
func whileEither(a, b context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(a))
	var open atomic.Int32
	open.Store(2)
	end := func() {
		if open.Add(-1) == 0 {
			cancel()
		}
	}
	stopA, stopB := context.AfterFunc(a, end), context.AfterFunc(b, end)
	return ctx, func() {
		stopA()
		stopB()
		cancel()
	}
}

// seekSpan is the length of the first request at a new playhead on a host
// whose requests carry a measured start cost. A 4 MiB request followed by a
// refill pays the start cost twice before the bytes after the first 4 MiB
// arrive; one request pays it once. The request is the host's adaptive span
// (at most 64 MiB, or the largest range request when the owner set one).
// Zero when read-ahead is fixed or off, the source is rate limited or a
// plugin stream, or the host has no adaptive span.
func (s *httpSource) seekSpan(maxRun int64) int64 {
	f := s.f
	if _, _, fixed := f.e.tuning(); fixed != 0 || f.isRateLimited() {
		return 0
	}
	if p, _ := f.payload(); p.PluginStream {
		return 0
	}
	span := min(f.readAheadSpan(maxRun), s.aheadBudget()/f.e.block)
	// A cap at or below the fresh-run size leaves the first request as it
	// was.
	if span <= min(maxRun, freshRunBlocks) {
		return 0
	}
	return span
}

// spanLimit is the longest adaptive span, in blocks, that read-ahead and a
// seek's first request may ask a slow-start host for: the largest range
// request when the owner set one, else the largest adaptive span.
func (e *Engine) spanLimit(maxRun int64) int64 {
	if e.svc.Config().ChunkBytes > 0 {
		return maxRun
	}
	return max(maxRun, maxAdaptiveSpan/e.block)
}

// noteSlowFilm tells the gate, once a second, that somebody watches a film for
// which one connection is not clearly faster. Downloads make room for it.
func (s *httpSource) noteSlowFilm() {
	now := s.f.e.now()
	s.mu.Lock()
	due := now.Sub(s.slowNoted) >= time.Second
	if due {
		s.slowNoted = now
	}
	s.mu.Unlock()
	if !due || !s.f.slowConnections() {
		return
	}
	p, _ := s.f.payload()
	s.f.e.gate.watchesSlowFilm(dialAddr(p.URL))
	s.f.e.mediaGate.watchesSlowFilm(mediaBudget)
}

type refillBatchKey struct{}

// downloadRequestSeconds is how long one request of a download should last.
const downloadRequestSeconds = 5

// readAhead is topped up only by a live reader; it has no background pump.
func (s *httpSource) readAhead(caller, epoch context.Context, from int64) {
	f := s.f
	maxRun, _, fixed := f.e.tuning()
	if fixed < 0 || core.EncoderWarmPending(caller) || f.isRateLimited() {
		return
	}
	s.mu.Lock()
	ctx, closed, paused, rate, measured, sequentialBytes := s.raCtx, s.closed, s.paused, s.sustain.rate, s.sustain.measured, s.sustain.sequentialBytes
	s.mu.Unlock()
	if closed || paused || ctx != epoch || ctx.Err() != nil {
		return
	}
	// Evaluate the source's current reserve when the transport actually dials,
	// including retries after a run has waited in admission.
	ctx = withAccountSample(inheritReadPriority(ctx, caller), caller)
	ctx = core.WithReadOrigin(ctx, "debrid.readahead", "after client read")
	ctx = context.WithValue(ctx, readAheadDialKey{}, func() bool { return s.readAheadDialUrgent(epoch) })
	capRuns := min(cap(f.conns), defaultHostConnections)
	if f.e.limit != nil {
		p, _ := f.payload()
		f.e.limit.mu.Lock()
		hostCap, _ := f.e.limit.limitLocked(dialAddr(p.URL))
		f.e.limit.mu.Unlock()
		capRuns = min(capRuns, hostCap)
	}
	f.bmu.Lock()
	tput := f.speedNowLocked()
	f.bmu.Unlock()
	budget := s.aheadBudget()
	window, parallel := sustainPolicy(rate, float64(f.bitrateFloor.Load()), tput, budget, fixed, capRuns, measured)
	baseRun := min(maxRun, freshRunBlocks)
	span := f.readAheadSpan(maxRun)
	if fixed == 0 && span > baseRun {
		window = max(window, min(budget, (span+maxRun)*f.e.block))
	}
	span = min(span, window/f.e.block)
	adaptive := span > baseRun
	healthy := measured && sequentialBytes > 0 && !s.readAheadDialUrgent(epoch)
	batch := int64(0)
	if healthy {
		target := int64(8 << 20)
		if parallel == 1 {
			for target < maxAdaptiveSpan && sequentialBytes >= 4*target {
				target *= 2
			}
		}
		batch = min(max(1, target/f.e.block), f.e.spanLimit(maxRun))
		batch = f.limitLargeRun(batch)
		if fixed == 0 {
			window = max(window, min(budget, 2*batch*f.e.block))
		}
		reserve := int64(max(rate, float64(f.bitrateFloor.Load())) * 2.5)
		batch = min(batch, max(1, (window-reserve)/f.e.block))
	}
	if core.DownloadRange(caller) && fixed == 0 && measured {
		// As fast as the server gives, with requests that last a few seconds
		// each: a fast line would ask for hundreds in a minute otherwise.
		conns := int64(max(1, capRuns))
		batch = f.limitLargeRun(max(maxRun, min(int64(tput*downloadRequestSeconds), budget/conns)/f.e.block))
		window = max(window, min(budget, conns*batch*f.e.block))
	}
	lastIdx := min(f.nblocks-1, from+window/f.e.block)
	run := baseRun
	if measured {
		run = maxRun
		if parallel == 1 && capRuns > 1 && !healthy && s.readAheadDialUrgent(epoch) {
			parallel = 2
		}
	}
	if adaptive {
		run = max(run, span)
	}
	if batch > 0 {
		run = f.limitLargeRun(max(run, batch))
	}
	for idx := from + 1; idx <= lastIdx; {
		present := f.present(idx)
		f.bmu.Lock()
		runs := f.runCount
		f.bmu.Unlock()
		if present {
			idx++
			continue
		}
		// Once the reserve is healthy, batch new space at the window
		// edge. A depleted reserve or an EOF tail can still refill now.
		if (adaptive || batch > 0) && lastIdx-idx+1 < run && lastIdx < f.nblocks-1 && !s.readAheadDialUrgent(epoch) {
			return
		}
		if runs >= parallel {
			return
		}
		// Never queue speculative flights. Playback may use the fourth
		// connection when measured demand requires it; prefetch still uses
		// only raSlots, and all dials retain their existing priority/cap.
		runCtx := ctx
		slot := f.raSlots
		select {
		case slot <- struct{}{}:
		default:
			if parallel <= cap(f.raSlots) {
				return
			}
			slot = f.sustainSlot
			select {
			case slot <- struct{}{}:
				runCtx = context.WithValue(ctx, sustainSlotKey{}, true)
			default:
				return
			}
		}
		n := min(run, lastIdx-idx+1)
		if n > maxRun {
			// A seek can learn a clip and retire its tail while this scan is
			// running. Refresh the span after finding the gap so those newly
			// available blocks use the limit the seek just learned.
			n = min(n, max(f.readAheadSpan(maxRun), f.limitLargeRun(batch)))
		}
		if !measured && !adaptive {
			// Share even a small startup horizon across all available slots,
			// including when the foreground run already covers its head.
			n = min(n, max(1, (lastIdx-idx+1)/int64(max(1, parallel-runs))))
		}
		if n > maxRun {
			runCtx = context.WithValue(runCtx, spanFallbackKey{}, maxRun)
		}
		if batch > 0 {
			minimum := int64(1)
			if !s.readAheadDialUrgent(epoch) {
				minimum = min(n, f.nblocks-idx)
			}
			runCtx = context.WithValue(runCtx, refillBatchKey{}, minimum)
		}
		if _, started := f.startRun(runCtx, idx, n, fetchReadAhead, true); !started {
			<-slot
			if runCtx.Err() != nil {
				return
			}
			idx++
			continue
		}
		idx += n
		if !adaptive {
			run = min(run*2, maxRun)
		}
	}
}
