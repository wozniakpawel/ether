package playback

import (
	"context"
	"math"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
)

// Seek warming. When an encoder run starts at a position, the first output
// segment needs every byte from the keyframe at or before the start to the
// keyframe after the segment ends: often a whole GOP or two. ffmpeg asks for
// those bytes only after it has spawned, re-read the header and located the
// cluster, and then reads them through one sequential stream. Warming fetches
// that span the moment the run is planned, from the container's keyframe
// index, split across parallel reads, so the encoder finds it in the cache.

const (
	warmMinBytes   = 2 << 20
	warmMaxBytes   = 48 << 20
	warmPartBytes  = 6 << 20
	warmParallel   = 4
	warmUnindexed  = 1 * time.Second // bounded fallback slack; not a guessed GOP
	warmReadBudget = 20 * time.Second
	// An own file is warmed by one reader, in order and in pieces of this size.
	// A mount like rclone follows an open file at one place only: with a second
	// reader every change between them ends its request and begins another.
	// What is read stays in the system's file cache for the encoder. A piece is
	// what the system asks such a mount for at once, so that a jump ends the
	// reading ahead with the request under way.
	warmOwnFilePiece = 128 << 10

	openingWarmOrigin      = "playback.opening_warm"
	openingWarmWindow      = 3 * time.Second
	openingWarmMinBytes    = 4 << 20
	openingWarmDefault     = 8 << 20
	openingWarmMaxBytes    = 24 << 20
	openingWarmMinFileSize = 1 << 20
)

type warmState struct {
	mu     sync.Mutex
	seq    uint64
	cancel context.CancelFunc
	ctx    context.Context
	gen    *generation
	lo     int64
	hi     int64
	active bool
	wake   chan struct{}
	parts  []*warmPart
	bytes  atomic.Int64
	jumped *generation // an own file whose encoder has started elsewhere than at 0
}

type warmPart struct {
	off, end int64
	done     chan struct{}
	ctx      context.Context
	mu       sync.Mutex
	data     []byte
	consumed int64
	retired  bool
	release  func()
}

func reserveWarmBytes(used *atomic.Int64, n, limit int64) bool {
	for current := used.Load(); current+n <= limit; current = used.Load() {
		if used.CompareAndSwap(current, current+n) {
			return true
		}
	}
	return false
}

func (m *Manager) warmBuffer(w *warmState, n int64) ([]byte, func()) {
	globalLimit := min(int64(warmParallel*warmMaxBytes), hoststat.OptionalMemoryLimit()/32)
	if !reserveWarmBytes(&w.bytes, n, warmMaxBytes) {
		return nil, nil
	}
	if !reserveWarmBytes(&m.warmBytes, n, globalLimit) {
		w.bytes.Add(-n)
		return nil, nil
	}
	return make([]byte, n), func() {
		w.bytes.Add(-n)
		m.warmBytes.Add(-n)
	}
}

func (p *warmPart) publish(data []byte, release func()) {
	p.mu.Lock()
	if p.retired || len(data) == 0 {
		if release != nil {
			release()
		}
	} else {
		p.data, p.release = data, release
	}
	p.mu.Unlock()
	close(p.done)
}

func (p *warmPart) clearLocked() {
	if p.release != nil {
		p.data = nil
		p.release()
		p.release = nil
	}
}

func (p *warmPart) retire() {
	p.mu.Lock()
	p.retired = true
	p.clearLocked()
	p.mu.Unlock()
}

func (p *warmPart) complete() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.consumed == p.end-p.off || int64(len(p.data)) == p.end-p.off
}

func (p *warmPart) read(dst []byte, off int64, consume bool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	start := off - p.off
	if start >= int64(len(p.data)) {
		return 0
	}
	got := copy(dst, p.data[start:])
	if consume && start <= p.consumed {
		p.consumed = max(p.consumed, start+int64(got))
		if p.consumed == int64(len(p.data)) {
			p.clearLocked()
		}
	}
	return got
}

func (w *warmState) clearPartsFrom(first int) {
	for _, p := range w.parts[first:] {
		p.retire()
	}
	w.parts = w.parts[:first:first]
}

func needsWarmBuffer(src core.MediaSource) bool {
	if _, local := src.(core.LocalFileSource); local {
		return false
	}
	if _, archive := src.(core.ArchiveVolumeSource); archive {
		return false // archives use their native fetch and cache policy
	}
	if source, ok := src.(interface{ NeedsEncoderWarmBuffer() bool }); ok {
		return source.NeedsEncoderWarmBuffer()
	}
	_, cached := src.(core.PrefetchReaderAt)
	return !cached
}

func (g *generation) encoderWarmPending(off int64) bool {
	w := &g.sess.warm
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.gen == g && w.active && w.ctx.Err() == nil && w.lo <= off && off < w.hi
}

// openingRead shares planned reads for HTTP sources without a provider
// cache. A failed warm leaves the normal foreground path free to retry.
func (g *generation) openingRead(ctx context.Context, dst []byte, off int64, consume bool) (got, limit int) {
	w := &g.sess.warm
	w.mu.Lock()
	limit = len(dst)
	var part *warmPart
	if w.gen == g {
		for _, p := range w.parts {
			if off < p.off {
				limit = int(min(int64(limit), p.off-off))
				break
			}
			if off < p.end {
				part = p
				limit = int(min(int64(limit), p.end-off))
				break
			}
		}
	}
	w.mu.Unlock()
	if part == nil {
		return 0, limit
	}
	select {
	case <-part.done:
	default:
		select {
		case <-part.done:
		case <-part.ctx.Done():
			return 0, limit
		case <-ctx.Done():
			return 0, limit
		}
	}
	return part.read(dst, off, consume), limit
}

// WarmInput prefetches the bytes an encoder run over [from, to) of the
// generation behind inputURL will need first. It returns at once; a newer
// warm for the same session cancels an older one.
func (m *Manager) WarmInput(inputURL string, from, to time.Duration) {
	g := m.generationFor(inputURL)
	if g == nil || to <= from {
		return
	}
	if from > 0 && g.ownFile() {
		// An encoder that starts here reads the header, the index and then the
		// film from here on, one after the other. Reading ahead beside it would
		// make a mount like rclone go back and forth (warmOwnFilePiece).
		w := &g.sess.warm
		w.mu.Lock()
		w.jumped = g
		if w.gen == g && w.cancel != nil {
			w.cancel()
		}
		w.mu.Unlock()
		return
	}
	lo, hi := g.warmSpan(from, to)
	if from == 0 {
		lo = 0 // include the container header and initial stream analysis
	}
	m.startWarmRange(g, "playback.seekwarm", "encoder GOP", from, to, lo, hi)
}

// warmGenerationOpening prefetches a bounded opening byte span starting at
// offset 0 as soon as a generation is adopted for interactive playback,
// overlapping segment 0 retrieval with the decision -> start.m3u8 round trip.
// WarmInput can extend this range or replace it after a seek.
func (m *Manager) warmGenerationOpening(g *generation) {
	hi := g.openingWarmSpan()
	if hi <= 0 {
		return
	}
	if g.ownFile() {
		m.warmOwnFileOpening(g, hi)
		return
	}
	m.startWarmRange(g, openingWarmOrigin, "opening GOP", 0, openingWarmWindow, 0, hi)
}

// warmOwnFileOpening reads an own file's beginning ahead unless the viewer has a
// saved place in the film: that play most likely goes on there, and the reading
// at 0 would only be in its way (WarmInput). One that starts over after all is
// read ahead once its encoder starts.
func (m *Manager) warmOwnFileOpening(g *generation, hi int64) {
	if g.sess == nil || !g.acquire() {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		g.release()
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() { // a busy database does not hold Play up
		defer m.wg.Done()
		defer g.release()
		m.warmOwnFileFromStart(g, hi)
	}()
}

func (m *Manager) warmOwnFileFromStart(g *generation, hi int64) (began bool) {
	ctx := g.ctx
	if ctx == nil {
		ctx = m.ctx
	}
	return !m.ResumeInProgress(ctx, g.sess.ident.userID, g.sess.ident.key) &&
		m.startWarmRange(g, openingWarmOrigin, "opening GOP", 0, openingWarmWindow, 0, hi)
}

func (g *generation) openingWarmSpan() int64 {
	if g == nil || g.src == nil {
		return 0
	}
	size := g.src.Size()
	if size <= openingWarmMinFileSize {
		return 0
	}
	var hi int64
	if tm := g.timeMapSnapshot(); tm.Valid() {
		_, hi = warmSpanFor(tm, 0, openingWarmWindow)
		if secs := tm.Duration.Seconds(); secs > 0 && float64(tm.Size)/secs >= 2.5e6 {
			hi = max(hi, openingWarmDefault)
		} else {
			hi = max(hi, openingWarmMinBytes)
		}
	} else {
		info := g.infoSnapshot()
		if info.BitrateKbps > 0 {
			hi = int64(info.BitrateKbps) * 125 * int64(openingWarmWindow/time.Second)
			hi = max(hi, openingWarmMinBytes)
		} else {
			hi = openingWarmDefault
		}
	}
	return min(hi, openingWarmMaxBytes, size)
}

func (m *Manager) startWarmRange(g *generation, origin, reason string, from, to time.Duration, lo, hi int64) bool {
	if g == nil || g.sess == nil || hi-lo < 1 || !g.acquire() {
		return false
	}
	s := g.sess
	parent := g.ctx
	if parent == nil {
		parent = m.ctx
	}
	s.warm.mu.Lock()
	if s.warm.jumped == g && origin == openingWarmOrigin {
		s.warm.mu.Unlock()
		g.release()
		return false
	}
	buffer := needsWarmBuffer(g.src)
	appendParts := func(ctx context.Context, start, end int64) {
		if buffer {
			for off := start; off < end; off += warmPartBytes {
				s.warm.parts = append(s.warm.parts, &warmPart{
					off: off, end: min(off+warmPartBytes, end), ctx: ctx, done: make(chan struct{}),
				})
			}
		}
	}
	overlaps := s.warm.gen == g && lo >= s.warm.lo && lo <= s.warm.hi
	if buffer {
		// A moving seek window replaces the old one before it can grow
		// beyond the session limit. Only extend from the original start.
		overlaps = overlaps && (lo == s.warm.lo || hi <= s.warm.hi)
		hi = min(hi, lo+warmMaxBytes)
	}
	if s.warm.active && overlaps && s.warm.ctx.Err() == nil {
		// Join the running warm instead of cancelling and restarting from 0.
		// If the new request extends past the current upper bound (e.g.
		// WarmInput extending past openingWarmMaxBytes), grow s.warm.hi in place.
		if hi > s.warm.hi {
			appendParts(s.warm.ctx, s.warm.hi, hi)
			s.warm.hi = hi
			if s.warm.wake != nil {
				select {
				case s.warm.wake <- struct{}{}:
				default:
				}
			}
		}
		s.warm.mu.Unlock()
		g.release()
		return false
	}
	// Keep completed HTTP parts when the encoder extends the opening after
	// the initial warm has finished. Retry from the first incomplete part.
	start, nextPart := lo, 0
	if buffer && overlaps && !s.warm.active {
		start = s.warm.lo
		for _, part := range s.warm.parts {
			select {
			case <-part.done:
				if part.complete() {
					start = part.end
					nextPart++
					continue
				}
			default:
			}
			break
		}
		if start >= hi {
			s.warm.mu.Unlock()
			g.release()
			return false
		}
		lo = s.warm.lo
	}
	warmCtx := core.WithWarmReadWindow(core.WithReadOrigin(parent, origin, reason), g.warmReads)
	ctx, cancel := context.WithTimeout(core.WithEncoderWarm(warmCtx), warmReadBudget)
	if s.warm.cancel != nil {
		s.warm.cancel()
	}
	wake := make(chan struct{}, 1)
	s.warm.seq++
	seq := s.warm.seq
	s.warm.cancel = cancel
	s.warm.ctx = ctx
	s.warm.clearPartsFrom(nextPart)
	appendParts(ctx, start, hi)
	s.warm.gen = g
	s.warm.lo = lo
	s.warm.hi = hi
	s.warm.active = true
	s.warm.wake = wake
	if buffer {
		context.AfterFunc(ctx, func() {
			s.warm.mu.Lock()
			if s.warm.seq == seq {
				s.warm.clearPartsFrom(0)
			}
			s.warm.mu.Unlock()
		})
	}
	s.warm.mu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancel()
		s.warm.mu.Lock()
		if s.warm.seq == seq {
			s.warm.active = false
			s.warm.wake = nil
		}
		s.warm.mu.Unlock()
		g.release()
		return false
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer g.release()
		defer func() {
			if !buffer {
				cancel()
			}
			s.warm.mu.Lock()
			if s.warm.seq == seq {
				s.warm.active = false
				s.warm.wake = nil
			}
			s.warm.mu.Unlock()
		}()
		started := time.Now()
		var wg sync.WaitGroup
		readers, piece := warmParallel, int64(math.MaxInt64)
		if g.ownFile() {
			readers, piece = 1, warmOwnFilePiece
		}
		sem := make(chan struct{}, readers)
		signalWake := func() {
			select {
			case wake <- struct{}{}:
			default:
			}
		}
		var mu sync.Mutex
		var warmed int64
		inFlight := 0
		off := start
		finalHi := hi
	parts:
		for {
			s.warm.mu.Lock()
			if s.warm.seq == seq {
				finalHi = s.warm.hi
			}
			targetHi := finalHi
			if ctx.Err() != nil {
				if s.warm.seq == seq {
					s.warm.active = false
					s.warm.wake = nil
				}
				s.warm.mu.Unlock()
				break parts
			}
			if off >= targetHi {
				if inFlight == 0 {
					// Atomically mark inactive under mu so no caller can extend
					// s.warm.hi after this goroutine decides to exit.
					if s.warm.seq == seq {
						s.warm.active = false
						s.warm.wake = nil
					}
					s.warm.mu.Unlock()
					break parts
				}
				s.warm.mu.Unlock()
				select {
				case <-wake:
				case <-ctx.Done():
					break parts
				}
				continue
			}
			s.warm.mu.Unlock()

			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				break parts
			}

			s.warm.mu.Lock()
			if s.warm.seq == seq {
				finalHi = s.warm.hi
			}
			targetHi = finalHi
			if off >= targetHi || ctx.Err() != nil || s.warm.seq != seq {
				s.warm.mu.Unlock()
				<-sem
				continue
			}
			n := min(warmPartBytes, targetHi-off)
			var part *warmPart
			if buffer {
				part = s.warm.parts[nextPart]
				nextPart++
				n = part.end - part.off
			}
			chunkOff := off
			off += n
			inFlight++
			s.warm.mu.Unlock()

			wg.Add(1)
			go func(off, n int64, part *warmPart) {
				defer func() {
					<-sem
					s.warm.mu.Lock()
					inFlight--
					s.warm.mu.Unlock()
					signalWake()
					wg.Done()
				}()
				var buf []byte
				var release func()
				if part != nil {
					buf, release = m.warmBuffer(&s.warm, n)
					if buf == nil {
						part.publish(nil, nil)
						return
					}
				} else {
					buf = make([]byte, min(n, piece))
				}
				var got int64
				for got < n && ctx.Err() == nil {
					size := min(n-got, piece)
					dst := buf[:size]
					if part != nil {
						dst = buf[got : got+size]
					}
					read, err := readMetadata(ctx, g, dst, off+got)
					got += int64(read)
					if err != nil || read < len(dst) {
						break
					}
				}
				if part != nil {
					part.publish(buf[:got], release)
				}
				mu.Lock()
				warmed += got
				mu.Unlock()
			}(chunkOff, n, part)
		}
		wg.Wait()
		m.log.Debug("encoder input prefetch finished", "session", s.id, "release", g.releaseID(),
			"origin", origin, "from", from, "to", to, "offset", start, "bytes", finalHi-start, "warmed", warmed,
			"prefetch_ms", time.Since(started).Milliseconds(), "cancelled", ctx.Err() != nil)
		if m.opts.TracePlayback {
			m.log.Info("seek warm", "session", s.id, "origin", origin, "from", from, "offset", start, "bytes", finalHi-start, "warmed", warmed, "took", time.Since(started), "cancelled", ctx.Err() != nil)
		}
	}()
	return true
}

// directSeekSpan reuses the encoder's indexed warm window in source byte
// coordinates. The source calls it only on a cold seek.
func (g *generation) directSeekSpan(offset int64) (int64, int64) {
	tm := g.timeMapSnapshot()
	if len(tm.Points) == 0 {
		return 0, 0
	}
	at := tm.TimeAt(offset)
	return warmSpanFor(tm, at, at+warmUnindexed)
}

// warmSpan is the byte range covering [from, to) snapped outward to
// keyframes when the index is known, padded by a GOP's worth otherwise.
func (g *generation) warmSpan(from, to time.Duration) (int64, int64) {
	return warmSpanFor(g.timeMapSnapshot(), from, to)
}
func warmSpanFor(tm TimeMap, from, to time.Duration) (int64, int64) {
	if !tm.Valid() {
		return 0, 0
	}
	var lo, hi int64
	if len(tm.Points) > 0 {
		lo = tm.WarmOffsetAt(from)
		hi = tm.Size
		for _, p := range tm.Points {
			if p.Time > to {
				hi = p.Offset
				break
			}
		}
	} else {
		lo = tm.WarmOffsetAt(from)
		hi = tm.OffsetAt(to + warmUnindexed/2)
	}
	if hi-lo < warmMinBytes {
		hi = lo + warmMinBytes
	}
	hi = min(hi, lo+warmMaxBytes, tm.Size)
	return max(0, lo), hi
}

// generationFor finds the live generation a loopback input URL names.
func (m *Manager) generationFor(inputURL string) *generation {
	u, err := url.Parse(inputURL)
	if err != nil {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "src" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tokens[parts[1]+"/"+parts[2]]
}

// readMetadata reads without counting as the viewer's sequential position,
// so warming never disturbs read-ahead or seek detection.
func readMetadata(ctx context.Context, g *generation, p []byte, off int64) (int, error) {
	// Providers can join overlapping demand with this prefetch while
	// preserving their own admission limits and seek tracking.
	if pr, ok := g.src.(core.PrefetchReaderAt); ok {
		return pr.ReadAtPrefetchContext(ctx, p, off)
	}
	if mr, ok := g.src.(core.MetadataReaderAt); ok {
		return mr.ReadMetadataAtContext(ctx, p, off)
	}
	if cr, ok := g.src.(core.ContextReaderAt); ok {
		return cr.ReadAtContext(ctx, p, off)
	}
	return g.src.ReadAt(p, off)
}

// WarmOffsetAt is a hint, not the decoder's seek position. A sparse or
// partial index can name a keyframe tens of seconds earlier: do not warm that
// entire gap. Interpolate within the same source timeline instead. Actual
// decoder seeks still use KeyframeOffsetAt and fetch their required GOP.
func (tm TimeMap) WarmOffsetAt(at time.Duration) int64 {
	if len(tm.Points) > 0 {
		for i := len(tm.Points) - 1; i >= 0; i-- {
			p := tm.Points[i]
			if p.Time <= at {
				if at-p.Time <= 6*time.Second {
					return p.Offset
				}
				break
			}
		}
	}
	estimate := tm.OffsetAt(at)
	slack := min(int64(4<<20), max(int64(0), estimate-tm.OffsetAt(max(0, at-warmUnindexed))))
	return max(0, estimate-slack)
}
