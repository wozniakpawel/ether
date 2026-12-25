package playback

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/articleprefix"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/sockerr"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// RemoteDeliveryEvent captures one sustained outbound write window on a remote
// direct-play HTTP stream so the upload budget estimator can observe real
// sustained throughput, buffer-starved clients, and TCP send congestion.
type RemoteDeliveryEvent struct {
	SessionID        string
	Bytes            int64
	Duration         time.Duration
	MediaBitrateKbps int
	TCPBacklogBytes  int
	TCPStall         sockerr.TCPStallKind
	BufferFilling    bool
	Starved          bool
}

const (
	// directBufferFillWindow bounds initial/post-seek buffer-fill observation
	// on a direct-play media range. Exited immediately if TCP_INFO observes
	// receiver-window limiting (client buffer full).
	directBufferFillWindow = 10 * time.Second

	// directRangeSeekSlack tolerates small overlaps or gaps between sequential
	// chunked Range requests so only genuine seeks re-arm buffer-fill mode.
	directRangeSeekSlack = 2 << 20

	// directSampleBytes limits TCP_INFO sampling frequency on small writes.
	directSampleBytes = 64 << 10
)

// SetRemoteDeliveryObserver installs an optional passive observer for remote
// direct-play delivery windows. LAN streams are never reported.
func (m *Manager) SetRemoteDeliveryObserver(fn func(RemoteDeliveryEvent)) {
	if m == nil {
		return
	}
	if fn == nil {
		m.remoteDelivery.Store(nil)
		return
	}
	m.remoteDelivery.Store(&fn)
}

func (m *Manager) notifyRemoteDelivery(ev RemoteDeliveryEvent) {
	if m == nil {
		return
	}
	if ptr := m.remoteDelivery.Load(); ptr != nil && *ptr != nil {
		(*ptr)(ev)
	}
}

type remoteDeliveryMeter struct {
	m            *Manager
	ctx          context.Context
	s            *session
	w            io.Writer
	pos          int64
	isMediaRange bool
	mediaKbps    int
	windowB      int64
	windowDur    time.Duration
	lastWriteDur time.Duration
	sinceSample  int64
	tcp          sockerr.TCPDeliveryTracker
	lastFlush    time.Time
	lastBufEv    int
}

// Flush forwards an HTTP flush to the response. It does not close the
// meter window; flush(now) does that.
func (rm *remoteDeliveryMeter) Flush() {
	if f, ok := rm.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (rm *remoteDeliveryMeter) Write(p []byte) (int, error) {
	rm.tcp.Begin(rm.ctx)
	if rm.windowB > 0 && (rm.lastWriteDur >= 5*time.Millisecond || rm.sinceSample >= directSampleBytes) {
		// Sample pre-write socket state when prior writes blocked or after a
		// full sampling stride: on a client-paced stream the kernel send buffer
		// is often already full with rwnd closed right before Write blocks.
		rm.tcp.Sample(rm.ctx)
	}
	start := rm.m.now()
	n, err := rm.w.Write(p)
	now := rm.m.now()
	dur := max(0, now.Sub(start))
	rm.lastWriteDur = dur
	if n > 0 {
		rm.pos += int64(n)
		if rm.isMediaRange {
			rm.s.directRangeEnd.Store(rm.pos)
		}
		rm.windowB += int64(n)
		rm.windowDur += dur
		rm.sinceSample += int64(n)
		if dur >= 5*time.Millisecond || rm.sinceSample >= directSampleBytes {
			rm.tcp.Sample(rm.ctx)
			rm.sinceSample = 0
		}
		if rm.lastFlush.IsZero() {
			rm.lastFlush = now
		}
		if now.Sub(rm.lastFlush) >= 2*time.Second {
			rm.flush(now)
		}
	}
	return n, err
}

func (rm *remoteDeliveryMeter) flush(now time.Time) {
	if rm.windowB == 0 {
		rm.windowDur = 0
		rm.sinceSample = 0
		rm.lastFlush = now
		return
	}
	backlog, stall := rm.tcp.Finish(rm.ctx)
	if rm.windowB >= 64<<10 && rm.windowDur >= 100*time.Millisecond {
		starved := false
		inactive := false
		bufferFilling := false
		rm.s.mu.Lock()
		inactive = rm.s.closed || rm.s.viewerState == "paused" || rm.s.viewerState == "stopped" || !rm.s.stopAt.IsZero() || rm.s.stoppedBySurface
		if !inactive {
			if !rm.s.caps.NoPlaybackTelemetry {
				if snap := rm.s.exp.snapshot(now); snap != nil && snap.BufferEvents > rm.lastBufEv {
					starved = true
					rm.lastBufEv = snap.BufferEvents
				}
			}
			if rm.isMediaRange && !rm.s.directFillUntil.IsZero() && !now.After(rm.s.directFillUntil) {
				bufferFilling = true
			}
			if stall == sockerr.TCPStallRwnd {
				// Peer receive window closed: client buffer is full.
				rm.s.directFillUntil = time.Time{}
			}
		}
		rm.s.mu.Unlock()
		if !inactive {
			rm.m.notifyRemoteDelivery(RemoteDeliveryEvent{
				SessionID:        rm.s.id,
				Bytes:            rm.windowB,
				Duration:         rm.windowDur,
				MediaBitrateKbps: rm.mediaKbps,
				TCPBacklogBytes:  backlog,
				TCPStall:         stall,
				BufferFilling:    bufferFilling,
				Starved:          starved,
			})
		}
	}
	rm.windowB = 0
	rm.windowDur = 0
	rm.sinceSample = 0
	rm.lastFlush = now
}

// beginDirectRangeLocked classifies a direct-play range request as a media
// playback range (excluding tiny header probes and near-EOF tail probes) and
// arms the initial/post-seek buffer-fill window when starting or jumping
// non-sequentially. Caller holds s.mu.
func (s *session) beginDirectRangeLocked(start, length int64, now time.Time) bool {
	tailProbe := s.virtual.Size > 64<<20 && start >= s.virtual.Size-(32<<20)
	isMediaRange := length >= 1<<20 && !tailProbe
	if !isMediaRange {
		return false
	}
	prevEnd := s.directRangeEnd.Load()
	if prevEnd < 0 || start < prevEnd-directRangeSeekSlack || start > prevEnd+directRangeSeekSlack {
		s.directFillUntil = now.Add(directBufferFillWindow)
		s.directRangeEnd.Store(start)
	}
	return true
}

var (
	// errDirectReadDeadline marks an active range that delivered no bytes
	// for the full direct-play read budget.
	errDirectReadDeadline = errors.New("playback: direct source stalled")
	// errRetired: the generation was swapped out between two reads.
	errRetired = errors.New("playback: source retired")
	// errEndResponse ends a range whose source generation has changed.
	errEndResponse = errors.New("playback: response ended for failover")
	// errShortSource: the source ended before the range did.
	errShortSource = errors.New("playback: source shorter than requested range")
)

// ServeRange serves the session's media to a client (direct play) with
// Range and If-Range support. Each response uses one source generation
// and its original byte coordinates. If the session switches sources, the
// player needs a new playback decision or a fresh file representation.
func (m *Manager) ServeRange(w http.ResponseWriter, r *http.Request, sessionID string) {
	m.serveRange(w, r, sessionID, true)
}

// ServeRelayedRange serves confirmed bytes through a peer.
func (m *Manager) ServeRelayedRange(w http.ResponseWriter, r *http.Request, sessionID string) {
	m.serveRange(w, r, sessionID, false)
}

func (m *Manager) serveRange(w http.ResponseWriter, r *http.Request, sessionID string, allowPrefix bool) {
	core.SetMediaPaced(w, false)
	s := m.lookup(sessionID)
	if s == nil {
		http.Error(w, "unknown playback session", http.StatusNotFound)
		return
	}
	if core.DownloadRange(r.Context()) {
		m.serveDownloadRange(w, r, s)
		return
	}
	if r.Method == http.MethodGet && !core.IsPlaybackProbe(r.Context()) {
		m.relayOriginal(s)
	}
	if measurement := core.MediaCapWaitFrom(r.Context()); measurement != nil {
		if g := s.current(); g != nil {
			if source, ok := g.src.(core.MediaCapWaitSource); ok && source.MediaCapWaitKnown() {
				measurement.MarkKnown()
			}
		}
	}
	if s.markDirectPlay() {
		m.recordTimelineContext(r.Context(), s, TimelineEvent{
			Kind:    "decision",
			Level:   "info",
			Message: "Delivery: Direct play",
			Detail:  "Serving original container byte ranges",
		})
		m.emitStreamDecision(s, "", core.Decision{
			Kind:      core.DecisionDirectPlay,
			VideoCopy: true,
			AudioCopy: true,
			Reason:    "Serving original container byte ranges",
		})
	}
	original := core.OriginalRangeFrom(r.Context())
	s.mu.Lock()
	recovered := s.originalRevision
	rangeGen := s.cur
	replaced := rangeGen != s.virtualGen
	compatible := s.directRangeCompatibleLocked()
	webdav := s.ident.surface == "webdav"
	if s.closed || (recovered != "" && original.Revision != recovered) || (recovered == "" && !compatible && !webdav) {
		s.mu.Unlock()
		// A remux handoff needs a new playback decision. The original file
		// URL still identifies the old container and its byte coordinates.
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "source changed; restart playback", http.StatusConflict)
		return
	}
	rep := representation{
		size:                  s.virtual.Size,
		etag:                  s.etag,
		modTime:               s.modTime,
		contentType:           s.contentType,
		deferStatusOnZeroRead: true,
	}
	name := s.name
	if recovered != "" && rangeGen != nil {
		rep.size = rangeGen.src.Size()
		rep.etag = `"` + recovered + `"`
		rep.modTime = time.Time{} // only the fresh revision validates replacement ranges
		name = rangeGen.src.Name()
	}
	if webdav {
		size, tag, ok := rangeGen.webDAVFileMetadata()
		if !ok {
			s.mu.Unlock()
			http.Error(w, "media source unavailable", http.StatusServiceUnavailable)
			return
		}
		rep.size, rep.etag, rep.modTime = size, tag, time.Time{}
		name = rangeGen.src.Name()
	}
	if rangeGen != nil {
		if ct := contentTypeForInfo(rangeGen.infoSnapshot(), name, sourceMIME(rangeGen.src)); ct != "" && ct != "application/octet-stream" {
			rep.contentType = ct
		}
	}
	policy, customResponse := core.RangeResponseFrom(r.Context())
	if recovered != "" && !webdav && policy.Serve == nil {
		policy.StrictRanges = true
		r = r.WithContext(core.WithRangeResponse(r.Context(), policy))
	}
	if customResponse && policy.MIME != nil {
		if pm := policy.MIME(name); pm != "" && (pm != "application/octet-stream" || !strings.HasPrefix(rep.contentType, "audio/")) {
			rep.contentType = pm
		}
	}
	s.mu.Unlock()
	rangeWriter, readCtx, endRange := newSessionRangeWriter(w, r.Context(), s.stopCtx, m.opts.WriteStallTimeout)
	defer endRange()
	if policy.FilterContentType != nil {
		rep.contentType = policy.FilterContentType(rep.contentType)
	}
	var grant *provisionalGrant
	if allowPrefix && m.articlePrefix.Load() && !replaced && recovered == "" && compatible &&
		articleprefix.Allowed(r) {
		grant = newProvisionalGrant(rangeGen)
	}
	freshCoordinates := recovered != "" || (webdav && (replaced || !compatible))
	capacityFailover := !webdav && recovered == "" && original.Revision == ""
	onOriginalLost := original.Lost
	rep.body = func(w io.Writer, start, length int64) error {
		s.activeReads.Add(1)
		defer s.activeReads.Add(-1)
		began := time.Now()
		var meter *remoteDeliveryMeter
		if m.remoteDelivery.Load() != nil {
			now := m.now()
			s.mu.Lock()
			isRemote := s.caps.Remote
			mediaKbps := 0
			lastBufEv := 0
			isMediaRange := false
			if isRemote {
				if g := s.cur; g != nil {
					info := g.infoSnapshot()
					mediaKbps = info.BitrateKbps
					if mediaKbps <= 0 && info.Size > 0 && info.Duration > 0 {
						mediaKbps = int(float64(info.Size*8) / info.Duration.Seconds() / 1000)
					}
				}
				if !s.caps.NoPlaybackTelemetry {
					if snap := s.exp.snapshot(now); snap != nil {
						lastBufEv = snap.BufferEvents
					}
				}
				isMediaRange = s.beginDirectRangeLocked(start, length, now)
			}
			s.mu.Unlock()
			if isRemote {
				meter = &remoteDeliveryMeter{
					m:            m,
					ctx:          readCtx,
					s:            s,
					w:            w,
					pos:          start,
					isMediaRange: isMediaRange,
					mediaKbps:    mediaKbps,
					lastFlush:    now,
					lastBufEv:    lastBufEv,
				}
				w = meter
			}
		}
		err := m.streamClientRange(withViewPolicy(readCtx, r), w, s, rangeGen, start, length, freshCoordinates, capacityFailover, grant)
		if errors.Is(err, core.ErrOriginalLost) && onOriginalLost != nil {
			onOriginalLost()
		}
		if meter != nil {
			meter.flush(m.now())
		}
		if m.opts.TracePlayback {
			m.log.InfoContext(r.Context(), "direct range", "session", s.id, "offset", start, "length", length,
				"took", time.Since(began), "err", err)
		}
		return err
	}
	serve := serveRepresentation
	if customResponse && policy.Serve != nil {
		serve = func(w http.ResponseWriter, r *http.Request, rep representation) error {
			return policy.Serve(w, r, core.RangeRepresentation{Size: rep.size, ETag: rep.etag, ContentType: rep.contentType, ModTime: rep.modTime, ServeBody: func(status int, start, length int64) error {
				return serveSingleRangeBody(w, r, status, start, length, rep.deferStatusOnZeroRead, rep.body)
			}})
		}
	}
	if err := serve(rangeWriter, r, rep); err != nil && r.Context().Err() == nil {
		m.log.DebugContext(r.Context(), "direct play response ended early", "session", s.id, "err", err)
		if grant != nil && errors.Is(err, articleprefix.ErrUnconfirmed) {
			// Unchecked bytes went out and did not confirm: the client must
			// see a broken response, not one that ends as if complete.
			panic(http.ErrAbortHandler)
		}
		if rangeWriter.status >= 200 && rangeWriter.status < 300 &&
			(errors.Is(err, errEndResponse) || errors.Is(err, errShortSource)) {
			// Headers already went out. Terminate the transport so the player
			// sees an interrupted transfer (including on multipart requests).
			rangeWriter.Flush()
			panic(http.ErrAbortHandler)
		}
	}
}

type directReadBudgetKey struct{}
type directBitrateRestartKey struct{}

// streamClient writes a range from the session's original file.
func (m *Manager) streamClient(ctx context.Context, w io.Writer, s *session, start, length int64) error {
	s.mu.Lock()
	g, compatible := s.cur, s.directRangeCompatibleLocked()
	s.mu.Unlock()
	if !compatible {
		return errEndResponse
	}
	return m.streamClientRange(ctx, w, s, g, start, length, false, true, nil)
}

func (m *Manager) streamClientRange(ctx context.Context, w io.Writer, s *session, g *generation, start, length int64, freshCoordinates, capacityFailover bool, grant *provisionalGrant) error {
	if ctx.Value(directReadBudgetKey{}) == nil {
		ctx = context.WithValue(ctx, directReadBudgetKey{}, 25*time.Second)
	}
	if g == nil || s.current() != g {
		return errEndResponse
	}
	if !freshCoordinates {
		ctx = context.WithValue(ctx, directBitrateRestartKey{}, true)
	}
	if failure := g.sourceFailure(); errors.Is(failure, core.ErrOriginalLost) {
		return failure
	}
	probeRead := core.IsPlaybackProbe(ctx)
	if !probeRead {
		s.noteDirectRead(start, start, g.src.Size(), m.now())
	}
	var rangeStarted time.Time
	var openingRange uint32
	if !core.IsPlaybackProbe(ctx) && s.startupRanges.Load() < 8 {
		openingRange = s.startupRanges.Add(1)
	}
	if m.opts.TracePlayback || (openingRange > 0 && openingRange <= 8) {
		rangeStarted = time.Now()
	}
	g.mu.Lock()
	media := g.info.StartupMedia
	if g.info.Estimated {
		media = core.MediaByteSpan{}
	}
	if media.End <= media.Start && g.info.KeyframesSource != "" && len(g.info.Keyframes) > 0 {
		// A cached index can establish media positions when the original probe
		// did not have container bounds. Never extend it into the unknown tail.
		first, last := g.info.Keyframes[0], g.info.Keyframes[len(g.info.Keyframes)-1]
		media = core.MediaByteSpan{Start: first.Offset, End: last.Offset + int64(max(1, last.SampleSize))}
	}
	g.mu.Unlock()
	writeOffset := start
	checkStartupMedia := !core.IsPlaybackProbe(ctx)
	count := func(n int) {
		now := m.now()
		nextOffset := writeOffset + int64(n)
		if n > 0 && checkStartupMedia && media.Overlaps(writeOffset, nextOffset) {
			s.noteStartupMedia(g, now)
			checkStartupMedia = false
		}
		writeOffset = nextOffset
		s.bytes.Add(int64(n))
		if n > 0 {
			if !rangeStarted.IsZero() {
				level := slog.LevelDebug
				if m.opts.TracePlayback {
					level = slog.LevelInfo
				}
				m.log.LogAttrs(ctx, level, "direct range first write",
					slog.String("session", s.id), slog.String("client_id", s.ident.clientID),
					slog.Int64("offset", start), slog.Int64("length", length),
					slog.Int64("first_write_ms", time.Since(rangeStarted).Milliseconds()))
				rangeStarted = time.Time{}
			}
			g.mu.Lock()
			g.retryEpoch++
			g.retryPending = false
			g.mu.Unlock()
			s.recordMediaBytes(n, now)
			if !probeRead {
				s.noteDirectRead(nextOffset-int64(n), nextOffset, g.src.Size(), now)
			}
			s.mu.Lock()
			if s.cur == g && s.decision == core.DecisionDirectPlay &&
				(s.deliveredOutput == nil || s.deliveredOutput.Decision != core.DecisionDirectPlay) &&
				!now.Before(s.deliveredOutputAt) {
				s.deliveredOutput = &core.PlayDelivery{Decision: core.DecisionDirectPlay, AudioCopy: true}
				s.deliveredOutputAt = now
			}
			s.mu.Unlock()
			if !core.IsPlaybackProbe(ctx) {
				m.activateDecisionSource(ctx, s)
			}
			m.recordDeliveredRelease(ctx, s, g)
		}
	}
	end := start + length
	var refusals refusalWait
	for srcpos := start; srcpos < end; {
		readCtx := ctx
		endRead := func() {}
		if g.ctx != nil && s.mediaBytes.Load() == 0 {
			// A startup handoff or terminal failure must wake the old range.
			var cancel context.CancelFunc
			readCtx, cancel = context.WithCancel(ctx)
			stop := context.AfterFunc(g.ctx, cancel)
			endRead = func() {
				stop()
				cancel()
			}
		}
		if s.ident.surface != "webdav" && !core.IsPlaybackProbe(readCtx) {
			readCtx = core.WithDirectSeekRead(readCtx, core.DirectSeekRead{Span: g.directSeekSpan, Length: end - srcpos})
		}
		n, rerr, werr := m.copyRange(readCtx, w, g, srcpos, end-srcpos, count, false, grant)
		endRead()
		if errors.Is(rerr, context.Canceled) && ctx.Err() == nil && g.ctx != nil && g.ctx.Err() != nil {
			s.mu.Lock()
			failed := s.startupFailed
			s.mu.Unlock()
			if failed {
				return errStartupSourceUnavailable
			}
			rerr = errRetired
		}
		srcpos += n
		if n > 0 {
			refusals.progress()
		}
		if werr != nil {
			return werr
		}
		if rerr == nil {
			continue
		}
		var at time.Duration
		usenetFull := errors.Is(rerr, core.ErrStreamLimit)
		switch {
		case usenetFull && (!capacityFailover || ctx.Err() != nil):
			m.emitSessionFailed(s, nil, "delivery", rerr)
			return rerr
		case grant != nil && errors.Is(rerr, articleprefix.ErrUnconfirmed):
			m.emitSessionFailed(s, nil, "delivery", core.ErrSourceUnavailable)
			return rerr
		case errors.Is(rerr, errRetired):
			if s.current() != g {
				return errEndResponse
			}
			return rerr
		case errors.Is(rerr, errStalledPlaybackRead):
			return core.ErrSourceUnavailable
		case errors.Is(rerr, errDirectReadDeadline) && ctx.Err() == nil:
			if freshCoordinates {
				m.emitSessionFailed(s, nil, "delivery", core.ErrSourceUnavailable)
				return core.ErrSourceUnavailable
			}
			// The backend has not returned a chunk in the entire budget;
			// do not wait for its internal retries before replacing it.
			m.log.WarnContext(ctx, "direct-play source read stalled", "session", s.id, "release", g.releaseID(), "offset", srcpos)
			m.recordTimelineContext(ctx, s, TimelineEvent{
				Kind:    "stall",
				Level:   "warn",
				Failing: true,
				Message: "Source read stalled during direct play",
				Detail:  releaseLabel(g.res.Release),
			})
			g.noteReadFailure(core.ErrSourceUnavailable)
			at = g.directFailureTime(srcpos)
			res, err := m.failoverWith(ctx, s, g, at, failoverOpts{reason: "media source stalled", strictDirect: true, stallRecovery: true})
			if err == nil && res == g {
				// The stall grace continued this release on a read the
				// client may never repeat. This path does not return a
				// retryable error, so arm the same bounded recovery the
				// recoverable path uses: a client that stops requesting
				// still ends or restarts within two windows (issue #169).
				m.limitDirectRetry(s, g, at)
			}
			if err != nil && !errors.Is(err, errRequireRemux) && ctx.Err() == nil {
				m.emitEvent("error", s, err)
				m.Stop(s.id)
			}
			return errEndResponse
		case errors.Is(rerr, context.Canceled):
			// A newer seek abandoned this read, not the source.
			return rerr
		case errors.Is(rerr, io.EOF) && srcpos >= g.src.Size():
			// The source reached its real end before the requested range did.
			return errShortSource
		case errors.Is(rerr, core.ErrOriginalLost):
			m.emitSessionFailed(s, nil, "delivery", rerr)
			g.noteReadFailure(rerr)
			if core.OriginalRangeFrom(ctx).Lost == nil {
				m.forgetUnreadable(s, g, "provider lost original file")
			}
			return rerr
		case (usenetFull || recoverableSourceFailure(rerr)) && ctx.Err() == nil:
			if freshCoordinates {
				m.recordProviderRefusal(ctx, s, rerr)
				m.emitSessionFailed(s, nil, "delivery", rerr)
				return rerr
			}
			boundedDirect := false
			if retry, ok := g.src.(core.DirectPlayRetrier); ok && errors.Is(rerr, core.ErrSourceUnavailable) && !permanentSourceFailure(rerr) {
				if !errors.Is(rerr, debrid.ErrProviderMediaRefused) && retry.RetryDirectPlay() {
					// Keep coordinates for a brief interruption, but arm the
					// bounded recovery even if the client never retries.
					m.log.WarnContext(ctx, "temporary direct-play read failure; retaining source for range retry", "session", s.id, "release", g.releaseID(), "offset", srcpos, "err", rerr)
					m.limitDirectRetry(s, g, g.directFailureTime(srcpos))
					return rerr
				}
				// A paused provider or an expired link needs a replacement.
				boundedDirect = true
			}
			if errors.Is(rerr, debrid.ErrProviderMediaRefused) {
				boundedDirect = true
			}
			reason := "source read failed during direct play"
			if usenetFull {
				reason = OwnerError(rerr)
			} else {
				g.noteReadFailure(rerr)
			}
			at = g.directFailureTime(srcpos)
			ng, err := m.failoverWith(ctx, s, g, at, failoverOpts{
				reason: reason, strictDirect: boundedDirect, quietFailure: usenetFull,
				missingArticle: errors.Is(rerr, core.ErrArticleMissing),
			})
			if errors.Is(err, errRequireRemux) {
				return errEndResponse
			}
			if err != nil {
				if usenetFull && ctx.Err() == nil {
					m.emitSessionFailed(s, nil, "delivery", rerr)
					return rerr
				}
				if wait, ok := refusals.allows(m.now(), rerr); ok && ctx.Err() == nil {
					m.noteRefusalWait(s, g, rerr, wait)
					if m.outlast(ctx, s, g, &refusals, wait) {
						continue
					}
				}
				if boundedDirect && ctx.Err() == nil {
					m.Stop(s.id)
					return errEndResponse
				}
				return err
			}
			if ng != g || s.current() != g {
				return errEndResponse
			}
			return rerr
		case errors.Is(rerr, io.EOF):
			return errShortSource
		default:
			return rerr
		}
	}
	return nil
}

// limitDirectRetry bounds an outage even if the client stops issuing ranges.
// Progress cancels the pending recovery, and each generation has one timer.
func (m *Manager) limitDirectRetry(s *session, g *generation, at time.Duration) {
	m.limitDirectRetryAfter(s, g, at, 25*time.Second)
}

func (m *Manager) limitDirectRetryAfter(s *session, g *generation, at, delay time.Duration) {
	g.mu.Lock()
	if g.retryPending {
		g.mu.Unlock()
		return
	}
	g.retryPending = true
	epoch := g.retryEpoch
	g.mu.Unlock()
	pending := func() bool {
		s.mu.Lock()
		inactive := s.closed || s.viewerState == "paused" || s.viewerState == "stopped" || !s.stopAt.IsZero() || s.stoppedBySurface
		s.mu.Unlock()
		if inactive {
			return false
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.retryPending && g.retryEpoch == epoch && !g.retired
	}
	go func() {
		// One spent stall grace re-waits in this goroutine rather than
		// re-arming through limitDirectRetryAfter: capturing one epoch at
		// arm time keeps the epoch guarantee, so a read that progresses
		// between windows disarms the watchdog instead of letting a stale
		// timer re-arm over recovered progress and escalate later.
		for {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-g.ctx.Done():
				timer.Stop()
				return
			}
			if !pending() {
				return
			}
			g.noteReadFailure(core.ErrSourceUnavailable)
			ctx, cancel := context.WithTimeout(g.ctx, 25*time.Second)
			res, err := m.failoverWith(ctx, s, g, at, failoverOpts{reason: "media source unavailable", stillNeeded: pending, strictDirect: true, stallRecovery: true})
			continued := err == nil && res == g && pending()
			if err != nil && !errors.Is(err, errRequireRemux) && pending() {
				m.emitEvent("error", s, err)
				m.Stop(s.id)
			}
			cancel()
			if !continued {
				return
			}
		}
	}()
}

// directRangeCompatibleLocked keeps the original HTTP representation immutable
// even after SetDecision clears RequiresRemux for a newly started HLS session.
func (s *session) directRangeCompatibleLocked() bool {
	return !s.closed && s.cur != nil && s.originalRevision == "" && !s.requiresRemux && !s.directBitrateRestart.Load() && s.cur == s.virtualGen
}

type chunk struct {
	buf *[]byte
	n   int
	err error
	// views, when set, hold the n bytes instead of buf: segment bytes the
	// source lent rather than copied (core.ViewReaderAt).
	views [][]byte
}

// write writes the chunk's bytes: its views in order, or its buffer.
func (c chunk) write(w io.Writer) (int, error) {
	if c.views == nil {
		return w.Write((*c.buf)[:c.n])
	}
	n := 0
	for _, v := range c.views {
		if len(v) == 0 {
			continue
		}
		k, err := w.Write(v)
		n += k
		if err != nil {
			return n, err
		}
		if k < len(v) {
			return n, io.ErrShortWrite
		}
	}
	return n, nil
}

// A cancelled request may leave a non-cooperative ReaderAt or Close running.
// Keep its slot until the producer actually exits, across all Managers using
// request retirement. Untracked callers preserve their existing admission.
const maxReadProducers = 128

var readProducers = make(chan struct{}, maxReadProducers)

// firstReadAlign bounds a response's first read: it ends at the next
// multiple of the debrid engine's block (its cache and publish unit), so the
// first bytes go out once one block has arrived rather than two or three.
const firstReadAlign = 512 << 10

type encoderRangeKey struct{}

// copyOnlyViewsKey disables ReadViewsAtContext on responses (HTTP/2) whose
// writer retains slice references in pooled frame metadata after Write returns.
type copyOnlyViewsKey struct{}

func withViewPolicy(ctx context.Context, r *http.Request) context.Context {
	if r != nil && r.ProtoMajor >= 2 {
		return context.WithValue(ctx, copyOnlyViewsKey{}, true)
	}
	return ctx
}

// provisionalGrant permits one first read from the generation chosen for the response.
type provisionalGrant struct {
	atomic.Bool
	gen *generation
}

func newProvisionalGrant(g *generation) *provisionalGrant {
	grant := &provisionalGrant{gen: g}
	grant.Store(true)
	return grant
}

// copyFrom copies up to length bytes of g's source starting at off into w,
// reading ahead of the writer in ChunkSize pieces. It returns the bytes
// written, the read error that stopped it (nil when length was copied) and
// any write error. A read error is reported only after every byte before
// the failure has been written.
func (m *Manager) copyFrom(ctx context.Context, w io.Writer, g *generation, off, length int64, onWrite func(int), background bool) (written int64, rerr, werr error) {
	return m.copyRange(ctx, w, g, off, length, onWrite, background, nil)
}

func (m *Manager) copyRange(ctx context.Context, w io.Writer, g *generation, off, length int64, onWrite func(int), background bool, grant *provisionalGrant) (written int64, rerr, werr error) {
	if length <= 0 {
		return 0, nil, nil
	}
	if !background {
		m.installDamageHandler(g)
		ctx = m.withUsenetRead(ctx, g)
	}
	var retired func()
	tracker := core.ReadRetirementFrom(ctx)
	inputRequest, _ := ctx.Value(encoderInputKey{}).(encoderInputRequestScope)
	input := inputRequest.scope
	if tracker != nil || input != nil {
		if err := ctx.Err(); err != nil {
			return 0, err, nil
		}
		select {
		case readProducers <- struct{}{}:
		default:
			return 0, core.ErrNotAvailable, nil
		}
		var requestDone, inputDone func()
		var inputCtx context.Context
		if tracker != nil {
			var ok bool
			requestDone, ok = tracker.Begin()
			if !ok {
				<-readProducers
				return 0, errRetired, nil
			}
		}
		if input != nil {
			var ok bool
			inputCtx, inputDone, ok = input.begin(g)
			if ok && inputCtx != inputRequest.reads {
				// A request admitted before a pause may reach the reader
				// after resume. It must not join the replacement run.
				inputDone()
				ok = false
			}
			if !ok {
				<-readProducers
				if requestDone != nil {
					requestDone()
				}
				return 0, errRetired, nil
			}
		}
		var stopInputCancel func() bool
		if inputCtx != nil {
			readCtx, cancel := context.WithCancel(ctx)
			stop := context.AfterFunc(inputCtx, cancel)
			defer cancel()
			stopInputCancel = stop
			ctx = readCtx
		}
		retired = func() {
			if stopInputCancel != nil {
				stopInputCancel()
			}
			<-readProducers
			if requestDone != nil {
				requestDone()
			}
			if inputDone != nil {
				inputDone()
			}
		}
	}
	if !g.acquire() {
		if retired != nil {
			retired()
		}
		return 0, errRetired, nil
	}
	// A tiny header or tail request is container discovery, not a playhead.
	if g.warmReads != nil && !background && off >= firstReadAlign && off < g.src.Size()-(32<<20) {
		g.warmReads.Observe(off)
		if g.prewarmReads != nil {
			g.prewarmReads.Observe(off)
		}
	}
	encoderRange, _ := ctx.Value(encoderRangeKey{}).(bool)
	indexedPreview, _ := ctx.Value(indexedPreviewReadKey{}).(bool)
	if !background && !indexedPreview && !core.IsSubtitleRead(ctx) {
		ctx = m.withUsenetPlaybackDemand(ctx, g, encoderRange)
	}
	copyOnlyViews, _ := ctx.Value(copyOnlyViewsKey{}).(bool)
	meter := !background && !core.IsPlaybackProbe(ctx)
	if meter && !g.sess.caps.NoPlaybackTelemetry {
		titleName := ""
		if g.sess.title != nil {
			titleName = g.sess.title.Title
		}
		ctx = core.WithPlaybackRead(ctx, core.PlaybackRead{
			PlayID: g.sess.id, TitleKey: g.sess.ident.key.String(), TitleName: titleName,
			ViewerID: g.sess.user.ID, ViewerName: cmp.Or(g.sess.user.Title, g.sess.user.Username),
			DeviceID: g.sess.caps.ClientID, DeviceName: cmp.Or(g.sess.caps.DeviceName, g.sess.caps.Device),
		})
	}
	ctx = core.WithReadOrigin(ctx, "playback.loopback", "client Range")
	ctx, cancelRead := context.WithCancelCause(ctx)
	cancel := func() { cancelRead(nil) }
	defer cancel()
	var interrupt context.CancelCauseFunc
	if meter && !encoderRange {
		interrupt = cancelRead
	}
	if meter && core.DirectSeekReadFrom(ctx).Length > 0 {
		if source, ok := g.src.(interface {
			WithDirectRange(context.Context, int64, int64) (context.Context, func())
		}); ok {
			var releaseRange func()
			ctx, releaseRange = source.WithDirectRange(ctx, off, length)
			defer releaseRange()
		}
	}
	g.sess.mu.Lock()
	analysis := background && g.sess.preparedOnly && g.sess.analysisSource
	active := g.sess.backgroundHold.active(m.now())
	g.sess.mu.Unlock()
	if analysis && !active {
		g.release()
		if retired != nil {
			retired()
		}
		return 0, core.ErrNotAvailable, nil
	}
	pool := &m.bufs
	depth := m.opts.ReadAhead
	if indexedPreview || core.IsSubtitleRead(ctx) {
		depth = 0
	}
	if core.IsSubtitleWindowRead(ctx) {
		// One bounded HTTP range becomes one source read. Usenet can
		// fetch its articles together while this response is waiting.
		pool = &m.analysisBufs
	}
	if analysis {
		if core.IsUnattendedMedia(g.ctx) {
			ctx = core.WithUnattendedMedia(ctx)
		}
		pool = &m.analysisBufs
		depth = min(max(depth, 1), 2)
	}
	ch := make(chan chunk, depth)
	go func() {
		defer func() {
			g.release()
			if retired != nil {
				retired()
			}
		}()
		defer close(ch)
		pos, rem := off, length
		first := !background
		if grant != nil && first && grant.gen == g &&
			!(encoderRange && g.encoderWarmPending(pos)) && grant.CompareAndSwap(true, false) {
			if _, concurrent := g.src.(core.ConcurrentRangeReaderAt); !concurrent {
				if src, ok := g.src.(core.ProvisionalReaderAt); ok {
					n, proceed := m.copyArticlePrefix(ctx, g, src, ch, pool, pos, rem, meter, encoderRange, interrupt)
					if !proceed {
						return
					}
					pos += n
					rem -= n
					first = false
				}
			}
		}
		for rem > 0 {
			if ctx.Err() != nil {
				return
			}
			bp := pool.Get().(*[]byte)
			want := int64(len(*bp))
			if first || indexedPreview {
				// The client is waiting for its first byte: read only up
				// to the next firstReadAlign boundary (one debrid block)
				// and write that at once instead of waiting for a whole
				// chunk. Later reads start aligned and use full chunks.
				first = false
				want = min(want, firstReadAlign-pos%firstReadAlign)
			}
			if rem < want {
				want = rem
			}
			var n int
			var err error
			var views [][]byte
			readAt := time.Now()
			var readFinished func()
			sourceCtx := ctx
			if encoderRange && !background && g.encoderWarmPending(pos) {
				sourceCtx = core.WithEncoderWarmPending(ctx)
			}
			if meter && g.sess.current() == g {
				readFinished = g.reads.beginRange(m.now(), pos, want, interrupt)
			}
			readCtx := sourceCtx
			cancelRead := func() {}
			var warmed int
			if !background {
				if retry, ok := g.src.(core.DirectPlayRetrier); ok && retry.RetryDirectPlay() {
					if budget, ok := ctx.Value(directReadBudgetKey{}).(time.Duration); ok && budget > 0 {
						readCtx, cancelRead = context.WithTimeout(sourceCtx, budget)
					}
				}
				var limit int
				warmed, limit = g.openingRead(readCtx, (*bp)[:want], pos, encoderRange)
				want = int64(limit)
			}
			if background {
				if core.IsWarmExtras(ctx) {
					n, err = warmMetadataSource{MediaSource: g.src, ctx: ctx, gen: g}.ReadMetadataAtContext(ctx, (*bp)[:want], pos)
				} else if cr, ok := g.src.(core.AnalysisReaderAt); ok && analysis {
					n, err = cr.ReadAtAnalysisContext(ctx, (*bp)[:want], pos)
				} else if cr, ok := g.src.(core.PrefetchReaderAt); ok {
					n, err = cr.ReadAtPrefetchContext(ctx, (*bp)[:want], pos)
				} else if cr, ok := g.src.(core.ContextReaderAt); ok {
					n, err = cr.ReadAtContext(ctx, (*bp)[:want], pos)
				} else {
					n, err = g.src.ReadAt((*bp)[:want], pos)
				}
			} else if err = readCtx.Err(); err != nil {
				// Waiting for a warmed part uses the same deadline as demand.
			} else if warmed > 0 {
				n = warmed
			} else if cr, ok := g.src.(core.ConcurrentRangeReaderAt); ok {
				// Each HTTP response owns its producer, including overlapping
				// direct-play Cues and mid-file seeks. The backend bounds stalls.
				// Do not retire its remaining blocks with a per-chunk context.
				n, err = cr.ReadAtConcurrentContext(sourceCtx, (*bp)[:want], pos)
			} else if cr, ok := g.src.(core.ContextReaderAt); ok {
				if vr, ok := g.src.(core.ViewReaderAt); ok && !copyOnlyViews {
					n, views, err = vr.ReadViewsAtContext(readCtx, (*bp)[:want], pos)
				} else {
					n, err = cr.ReadAtContext(readCtx, (*bp)[:want], pos)
				}
			} else {
				n, err = g.src.ReadAt((*bp)[:want], pos)
			}
			if err != nil && errors.Is(readCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
				err = errDirectReadDeadline
			}
			cancelRead()
			if stats, _ := ctx.Value(probeRangeReadsKey{}).(*probeRangeReads); stats != nil {
				stats.reads.Add(1)
				stats.bytes.Add(int64(n))
			}
			if readFinished != nil {
				readFinished()
			}
			if n > 0 && meter && g.sess.current() == g {
				m.noteStalledRangeRead(g, pos, int64(n))
			}
			if n > 0 && meter && g.sess.isRegistered() && g.sess.current() == g {
				now := m.now()
				// An encoder can open several overlapping HTTP ranges in
				// one playback epoch. Seek evidence comes from the muxer.
				if encoderRange || !g.sess.noteReadPos(pos, n, now, m.opts.SpeedGrace) {
					g.sess.noteFetch(n, time.Since(readAt), now)
				}
				if rep, ok := g.src.(core.SourceDeliveryReporter); ok {
					g.sess.recordDelivery(rep.SourceDelivery(), now)
				}
			}
			if int64(n) == want && errors.Is(err, io.EOF) {
				err = nil
			}
			if background && err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
				g.backgroundReadErrors.Add(1)
			}
			if err == nil && n == 0 {
				err = io.ErrNoProgress
			}
			if err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, errDirectReadDeadline) && !errors.Is(err, core.ErrStreamLimit) && !recoverableSourceFailure(err) {
				// An active reader cannot produce a usable source after an
				// unclassified ReadAt failure either. Preserve the cause but
				// treat it as a transient source failure, never a permanent
				// release rejection or a reason to use estimated probe facts.
				err = fmt.Errorf("%w: %w", core.ErrSourceUnavailable, err)
			}
			if views != nil {
				pool.Put(bp)
				bp = nil
			}
			select {
			case ch <- chunk{buf: bp, n: n, err: err, views: views}:
			case <-ctx.Done():
				if bp != nil {
					pool.Put(bp)
				}
				return
			}
			if err != nil {
				return
			}
			pos += int64(n)
			rem -= int64(n)
		}
	}()
	flushFirst := !background
	// Scoped background reads share the input's lifetime. Only primary input
	// responses contribute to the encoder watchdog's view of source delivery.
	trackInput := input != nil && meter
	direct, _ := ctx.Value(directBitrateRestartKey{}).(bool)
	for {
		var c chunk
		var ok bool
		if trackInput {
			select {
			case c, ok = <-ch:
			default:
				input.waitingForData.Add(1)
				c, ok = <-ch
				input.waitingForData.Add(-1)
			}
		} else {
			c, ok = <-ch
		}
		if !ok {
			break
		}
		if direct && g.sess.directBitrateRestart.Load() {
			cancel()
			if c.buf != nil {
				pool.Put(c.buf)
			}
			for pending := range ch {
				if pending.buf != nil {
					pool.Put(pending.buf)
				}
			}
			return written, errEndResponse, nil
		}
		if c.n > 0 {
			if trackInput {
				input.pendingWrites.Add(1)
			}
			var writeAt time.Time
			if direct && meter {
				writeAt = time.Now()
			}
			k, err := c.write(w)
			if k > 0 && !writeAt.IsZero() {
				elapsed, now := time.Since(writeAt), m.now()
				g.sess.speedMu.Lock()
				g.sess.clientWrites.add(int64(k), elapsed, now)
				g.sess.speedMu.Unlock()
			}
			if trackInput {
				if k > 0 {
					input.lastWrite.Store(time.Now().UnixNano())
					input.written.Add(int64(k))
				}
				input.pendingWrites.Add(-1)
			}
			written += int64(k)
			if onWrite != nil {
				onWrite(k)
			}
			if err == nil && k < c.n {
				err = io.ErrShortWrite
			}
			if err == nil && flushFirst {
				flushFirst = false
				if written < length {
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
				}
			}
			if err != nil {
				if c.buf != nil {
					pool.Put(c.buf)
				}
				cancel()
				for c := range ch {
					if c.buf != nil {
						pool.Put(c.buf)
					}
				}
				return written, nil, err
			}
		}
		if c.buf != nil {
			pool.Put(c.buf)
		}
		if c.err != nil {
			if errors.Is(context.Cause(ctx), errStalledPlaybackRead) {
				return written, errStalledPlaybackRead, nil
			}
			return written, c.err, nil
		}
	}
	if err := ctx.Err(); err != nil && written < length {
		if errors.Is(context.Cause(ctx), errStalledPlaybackRead) {
			return written, errStalledPlaybackRead, nil
		}
		return written, err, nil
	}
	return written, nil, nil
}

// serveLoopback serves /src/{session}/{token}: one generation's source,
// byte for byte, to ffmpeg on 127.0.0.1. A read that hits missing articles
// ends the response and, for a live session, fails over in the background
// so the HLS session restarts on the next release.
func (m *Manager) serveLoopback(w http.ResponseWriter, r *http.Request) {
	response := &loopbackResponse{ResponseWriter: w}
	w = response
	var g *generation
	var playbackRead, preparingCopy bool
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		if recovered == http.ErrAbortHandler {
			panic(recovered) // An intentional abort after a partial response.
		}
		sessionID := r.PathValue("session")
		m.log.Error("playback loopback panicked", "session", sessionID, "panic", recovered, "stack", string(debug.Stack()))
		if playbackRead {
			reason := errors.New("Ether could not read the video file")
			if preparingCopy {
				reason = errors.New("Ether could not prepare the video for copying")
			}
			m.recordLoopbackFailure(g, reason)
		}
		if response.committed {
			// A partial media response must end without a successful HTTP terminator.
			panic(http.ErrAbortHandler)
		}
		w.Header().Del("Content-Length")
		w.Header().Del("Content-Range")
		w.Header().Del("ETag")
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}()
	m.mu.Lock()
	g = m.tokens[r.PathValue("session")+"/"+r.PathValue("token")]
	m.mu.Unlock()
	if g == nil {
		http.Error(w, "gone", http.StatusGone)
		return
	}
	var inputErr error
	r, inputErr = m.encoderInputRequest(r, g)
	if inputErr != nil {
		http.Error(w, "unverified input", http.StatusForbidden)
		return
	}
	s := g.sess
	registered := s.isRegistered()
	background := r.URL.Query().Get("background") == "1"
	preview, valid := m.previewRead(r)
	if !valid {
		http.Error(w, "expired preview input", http.StatusGone)
		return
	}
	playbackRead = !background && preview == nil && r.URL.Query().Get("probe") != "1"
	if registered && !background && preview == nil && s.caps.BroadcastBitrateKbps == 0 && permanentSourceFailure(g.sourceFailure()) {
		m.backgroundFailover(s, g, 0)
		http.Error(w, "gone", http.StatusGone)
		return
	}
	if cluster := r.URL.Query().Get("cluster"); cluster != "" && preview == nil {
		m.serveIndexedLoopback(w, r, g, cluster)
		return
	}
	// ffmpeg and background probes are producers, not viewers. Their reads
	// must not keep an abandoned playback alive.
	rep := representation{
		size:        g.src.Size(),
		etag:        `"` + g.releaseID() + "-" + g.token[:8] + `"`,
		contentType: contentTypeForInfo(g.infoSnapshot(), g.src.Name(), sourceMIME(g.src)),
	}
	if preview != nil && len(preview.header) != 0 {
		rep.size = min(previewReadBudget, rep.size+int64(len(preview.header))-preview.cluster)
	}
	readCtx := context.WithValue(withViewPolicy(r.Context(), r), encoderRangeKey{}, true)
	if r.URL.Query().Get("probe") == "1" {
		readCtx = core.WithPlaybackProbe(readCtx)
		if progress := g.startupProbeProgress.Load(); !background && progress != nil {
			readCtx = core.WithSourceProgress(readCtx, progress)
		}
	}
	if background && (r.URL.Query().Get("subtitle") == "1" || preview != nil && preview.subtitle) {
		readCtx = core.WithSubtitleRead(readCtx)
	}
	// The quick index read in the background also stops for a pause that another
	// file or an API call caused. FFmpeg's own read of the link decides.
	scopedSubtitle := preview == nil && !background && r.URL.Query().Get("subtitle") == "1" &&
		r.Context().Value(encoderInputKey{}) != nil
	if scopedSubtitle {
		rep.deferStatusOnZeroRead = true
		r = r.WithContext(context.WithValue(r.Context(), scopedSubtitleResponseKey{}, true))
	}
	if background && r.URL.Query().Get("probe") == "1" {
		g.mu.Lock()
		warm := g.warmTrackProbe
		g.mu.Unlock()
		if warm != nil {
			ctx, cancel := context.WithCancel(core.WithWarmExtras(readCtx))
			stop := context.AfterFunc(warm, cancel)
			defer stop()
			defer cancel()
			if warm.Err() != nil {
				cancel()
			}
			readCtx = ctx
		}
	}
	if background {
		g.backgroundRequests.Add(1)
		defer g.backgroundRequests.Add(-1)
	}
	count := func(n int) {
		if background {
			g.backgroundReadBytes.Add(int64(n))
		}
		if registered && !background {
			s.bytes.Add(int64(n))
		}
	}
	rep.body = func(w io.Writer, start, length int64) error {
		if preview != nil {
			ctx, cancel := context.WithCancel(readCtx)
			defer cancel()
			stop := context.AfterFunc(preview.ctx, cancel)
			defer stop()
			if preview.local {
				ctx = context.WithValue(ctx, indexedPreviewReadKey{}, true)
				_, rerr, werr := m.copyFrom(ctx, scopedReadBudgetWriter{Writer: w, job: preview}, g, start, length, count, true)
				return errors.Join(rerr, werr)
			}
			if preview.subtitle {
				if preview.transportSubtitle && length <= core.SubtitleWindowRangeSize {
					ctx = core.WithSubtitleWindowRead(ctx)
				}
				began := time.Now()
				n, rerr, werr := m.copyFrom(ctx, scopedReadBudgetWriter{Writer: w, job: preview}, g, start, length, count, true)
				err := errors.Join(rerr, werr)
				if m.opts.TracePlayback {
					m.log.Info("subtitle window source range", "session", s.id, "offset", start, "length", length,
						"written", n, "took", time.Since(began), "err", err)
				}
				return err
			}
			var release func()
			length, release = preview.reserve(length)
			defer release()
			if length == 0 {
				return io.EOF
			}
			if headerSize := int64(len(preview.header)); headerSize != 0 {
				if start < headerSize {
					n, err := w.Write(preview.header[start:min(start+length, headerSize)])
					preview.remaining.Add(-int64(n))
					if err != nil {
						return err
					}
					if n != int(min(length, headerSize-start)) {
						return io.ErrShortWrite
					}
					if int64(n) == length {
						return nil
					}
					start += int64(n)
					length -= int64(n)
				}
				start += preview.cluster - headerSize
				ctx = context.WithValue(ctx, indexedPreviewReadKey{}, true)
			}
			// Quantities reserved for this read are refunded for bytes not sent.
			started := time.Now()
			n, rerr, werr := m.copyFrom(ctx, w, g, start, length, count, true)
			preview.remaining.Add(-n)
			if len(preview.header) != 0 {
				m.log.Debug("indexed seek preview range", "session", g.sess.id, "offset", start, "bytes", n, "elapsed", time.Since(started), "err", errors.Join(rerr, werr))
			}
			return errors.Join(rerr, werr)
		}
		bodyCtx := readCtx
		if stats := g.probeRangeReads.Load(); stats != nil && core.IsPlaybackProbe(bodyCtx) {
			stats.ranges.Add(1)
			bodyCtx = context.WithValue(bodyCtx, probeRangeReadsKey{}, stats)
		}
		s.mu.Lock()
		startupEpoch := s.startupDeliveryEpoch
		tracksStartup := playbackRead && !core.IsPlaybackProbe(bodyCtx) && s.tracksStartupDeliveryLocked(g)
		s.mu.Unlock()
		began, first := time.Now(), true
		timed := func(n int) {
			if first {
				first = false
				// ffmpeg waits on this byte at every start and seek.
				if wait := time.Since(began); wait > 250*time.Millisecond && !background {
					if tracksStartup && wait >= startupStallEvidence {
						s.noteStartupDeliveryInterruption(g, startupEpoch)
					}
					m.log.Info("slow source start", "session", s.id, "release", g.releaseID(), "offset", start, "wait", wait)
				}
			}
			core.NoteSourceBytesRead(readCtx, n)
			count(n)
		}
		read := func(ctx context.Context, g *generation, off, length int64) (int64, error, error) {
			return m.copyFrom(ctx, w, g, off, length, timed, background)
		}
		copyInput := m.copyEncoderInput
		if background || scopedSubtitle {
			copyInput = func(ctx context.Context, read writerTo, g *generation, off, length int64) (int64, error, error) {
				return read(ctx, g, off, length)
			}
		}
		n, rerr, werr := copyInput(bodyCtx, read, g, start, length)
		if m.opts.TracePlayback {
			m.log.Info("loopback read", "session", s.id, "offset", start, "length", length, "written", n,
				"took", time.Since(began), "background", background, "err", errors.Join(rerr, werr))
		}
		cooling := scopedSubtitle && errors.Is(rerr, debrid.ErrRateLimited) && core.SourceRetryAt(rerr).After(m.now())
		if cooling {
			g.subtitleCooldown.Store(&rerr)
		}
		if werr != nil {
			return werr
		}
		if !background && scopedSubtitle {
			m.noteEncoderReadFailure(readCtx, g, start+n, rerr)
		}
		return rerr
	}
	if r.URL.Query().Get(transcode.HEVCConfigInputQuery) == "1" && preview == nil && !background &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead) {
		preparingCopy = true
		view, err := m.hevcCopyInput(readCtx, g)
		preparingCopy = false
		if err != nil {
			m.log.Debug("HEVC copy configuration unavailable", "session", s.id, "err", err)
			if playbackRead && readCtx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, errRetired) {
				m.recordLoopbackFailure(g, fmt.Errorf("Ether could not prepare the video for copying: %w", err))
			}
			http.Error(w, "HEVC configuration unavailable", http.StatusUnprocessableEntity)
			return
		}
		rawBody := rep.body
		rep.size = view.size
		rep.etag = strings.TrimSuffix(rep.etag, `"`) + `-hevc"`
		rep.body = func(w io.Writer, start, length int64) error {
			return view.writeRange(w, start, length, rawBody)
		}
	}
	if err := serveRepresentation(w, r, rep); err != nil && r.Context().Err() == nil {
		m.log.Debug("loopback response ended early", "session", s.id, "err", err)
	}
}

type loopbackResponse struct {
	http.ResponseWriter
	committed bool
}

func (w *loopbackResponse) WriteHeader(status int) {
	w.committed = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *loopbackResponse) Write(p []byte) (int, error) {
	w.committed = true
	return w.ResponseWriter.Write(p)
}

func (w *loopbackResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *loopbackResponse) Flush() {
	_ = w.FlushError()
}

func (w *loopbackResponse) FlushError() error {
	w.committed = true
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (m *Manager) recordLoopbackFailure(g *generation, err error) {
	m.recordEncoderFailure(g, OwnerError(err), true)
}

func (m *Manager) noteEncoderReadFailure(ctx context.Context, g *generation, offset int64, err error) {
	if !recoverableSourceFailure(err) || ctx.Err() != nil {
		return
	}
	firstPermanent := g.noteReadFailure(err)
	s := g.sess
	if firstPermanent || (!permanentSourceFailure(err) && !errors.Is(err, debrid.ErrProviderMediaRefused)) {
		m.log.Warn("source read failed", "session", s.id, "release", g.releaseID(), "offset", offset, "err", err)
	}
	if s.isRegistered() {
		if !core.IsPlaybackProbe(ctx) {
			m.recordLoopbackFailure(g, err)
		}
		m.backgroundFailover(s, g, g.timeMapSnapshot().TimeAt(offset))
	}
}

// backgroundFailover fails a session over outside any request, for errors
// seen by ffmpeg on the loopback server.
func (m *Manager) backgroundFailover(s *session, g *generation, at time.Duration) {
	// A channel clock owns decoder recovery and its programme offset. ffmpeg
	// also reads the file tail for metadata: mapping that byte to time seeks
	// to EOF, not to the airing position. It has no HLS session to swap here.
	if s.caps.BroadcastBitrateKbps > 0 {
		return
	}
	if s.isClosed() || s.current() != g || !g.backgroundFailover.CompareAndSwap(false, true) {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		g.backgroundFailover.Store(false)
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer g.backgroundFailover.Store(false)
		ctx, cancel := context.WithTimeout(m.ctx, m.opts.FailoverTimeout)
		defer cancel()
		// Retiring the old generation is part of a successful input swap;
		// only stopping the session should cancel that swap's context.
		if s.stopCtx != nil {
			stop := context.AfterFunc(s.stopCtx, cancel)
			defer stop()
		}
		reason := "source read failed while transcoding"
		if failure := g.sourceFailure(); failure != nil {
			reason = OwnerError(failure)
		}
		if _, err := m.failoverWith(ctx, s, g, at, failoverOpts{
			reason:         reason,
			preserveBuffer: true,
			followPlayer:   true,
			inputFailure:   true,
		}); err != nil && ctx.Err() == nil && !errors.Is(err, errRequireRemux) && !errors.Is(err, core.ErrVersionUnreadable) {
			m.log.Error("background failover failed", "session", s.id, "err", err)
		}
	}()
}
