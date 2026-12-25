package livetv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/encguard"
	"github.com/braedonsaunders/ether/internal/textclip"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// The relay (ffmpeg copy or conversion) also publishes onto an owned
// timeline. The ffmpeg session is only a producer: when its source stalls,
// when the session gives up, or when copy mode cannot cut a segment because
// keyframes stopped arriving, Ether replaces the producer (another source,
// or the same input re-encoded) and splices the result in with a
// discontinuity while slate keeps the client's playlist moving.

// localRelayOrigin reads a local relay session's playlist and segments.
type localRelayOrigin struct {
	hls  core.HLSSession
	name string
}

func (o *localRelayOrigin) label() string { return o.name }

func (o *localRelayOrigin) media(ctx context.Context) ([]byte, *url.URL, error) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/index.m3u8", nil).WithContext(ctx)
	if relay, ok := o.hls.(interface {
		ServeRelayPlaylist(http.ResponseWriter, *http.Request) error
	}); ok {
		if err := relay.ServeRelayPlaylist(rec, req); errors.Is(err, transcode.ErrTooManyTranscodes) {
			return nil, nil, fmt.Errorf("%w: %w", errOriginEnded, err)
		}
	} else {
		o.hls.ServePlaylist(rec, req)
	}
	if rec.Code != http.StatusOK {
		return nil, nil, fmt.Errorf("livetv: relay playlist status %d: %w", rec.Code, errOriginEnded)
	}
	return rec.Body.Bytes(), nil, nil
}

func (o *localRelayOrigin) get(ctx context.Context, uri string, _, _ int64) ([]byte, error) {
	name := uri
	if u, err := url.Parse(uri); err == nil {
		name = u.Path
	}
	n, ok := transcode.ParseSegmentName(name)
	if !ok {
		return nil, fmt.Errorf("livetv: unknown relay resource %q", name)
	}
	rec := httptest.NewRecorder()
	o.hls.ServeSegment(rec, httptest.NewRequest(http.MethodGet, "/"+strings.TrimPrefix(name, "/"), nil).WithContext(ctx), n)
	if rec.Code != http.StatusOK && rec.Code != http.StatusPartialContent {
		return nil, fmt.Errorf("livetv: relay segment %d status %d", n, rec.Code)
	}
	return rec.Body.Bytes(), nil
}

type relayProducer struct {
	provider     providerTracker
	providerFeed atomic.Pointer[steadyFeed]
	shared       bool
	s            *Service
	tl           *ownedTimeline
	log          *slog.Logger
	sess         atomic.Pointer[session]
	caps         core.ClientCaps // the relay's output capabilities

	launchMu         sync.Mutex // serializes replacement with background overlap startup
	mu               sync.Mutex
	hls              core.HLSSession
	cancel           context.CancelFunc
	info             core.MediaInfo // the current source's probe
	dec              core.Decision
	cut              time.Duration
	gen              int
	ingest           *hlsIngest
	escalated        bool
	retainingCopy    bool // the encoder starts on the first unaired copy cut
	copyFirst        bool
	renewalPositions relaySourcePositions // retained across failed renewal attempts in the run loop
	// hedge is a re-encode started beside a copy producer that is slow to
	// cut its first segment; whichever cuts first becomes the producer.
	hedge *relayHedge
	// overlap is a producer started on the input's new format the moment
	// the tap saw its program change, before the old producer could cut a
	// mislabeled segment; formatGen is the program generation in use.
	overlap   *relayHedge
	formatGen uint64
	// steady is a Steady hand-off feed that replaced the relay; steadyReady
	// one waiting for the run loop to splice it in.
	steady        SteadyFeed
	steadyReady   SteadyFeed
	steadyClass   string
	steadyBusy    bool
	steadyRetryAt time.Time
	// churnAt and slateRuns are the run loop's own (no lock).
	churnAt   []time.Time
	slateRuns int
	producing atomic.Bool
	// openingBusy lets the tune deadline report local encoder admission.
	openingBusy atomic.Bool
	// damaged is set when a copy segment failed its decode check: the
	// source is delivering damage copy passes straight to the player.
	damaged atomic.Bool
	// reformat holds the source's new format when copy output stopped
	// matching its own PMT; the producer reopens on the new format.
	reformat      *mediaFormat
	reopened      time.Time
	startedAt     time.Time
	progress      time.Time
	openedMedia   bool // true once the current producer published an aligned segment
	droppedSkewed int  // unaligned opening segments dropped for the current producer
	closed        bool
	firstExit     error // first encoder failure before the timeline opens
}

// bind points the producer at the published session after a staged tune.
func (p *relayProducer) bind(ss *session) { p.sess.Store(ss) }

// relayTargetFloor is the cut itself: an Apple player reloads a changed
// live playlist only once per target duration, so a target longer than the
// segments delivers each one late. Copy cuts at the first source keyframe
// after the cut, and the first segments' real lengths raise the target for a
// longer GOP.
func relayTargetFloor(cut time.Duration) time.Duration {
	return cut
}

// startOwnedRelay starts the first relay producer and its timeline.
func (s *Service) startOwnedRelay(ctx context.Context, ss *session, info core.MediaInfo, caps core.ClientCaps, dec core.Decision, cut time.Duration) (*ownedLease, error) {
	if !ss.ephemeral && !ss.caps.LiveRecoveryEncode && ss.info.Channel.Kind == "iptv" {
		return s.acquireOwnedRelay(ctx, ss, info, caps, dec, cut)
	}
	p := s.newRelayProducer(ss, info, caps, dec, cut)
	if err := p.start(ctx, info, dec, cut, false, true); err != nil {
		return nil, err
	}
	return s.runRelay(ss, p), nil
}

// relayStartWait bounds how long an owned relay timeline holds its first
// playlist while gathering enough startup depth (at least two segments and
// ~2x target) so a player does not stall on a single short opening segment.
const relayStartWait = 6 * time.Second

const browserOpeningSegments = 3

func (s *Service) newRelayProducer(ss *session, info core.MediaInfo, caps core.ClientCaps, dec core.Decision, cut time.Duration) *relayProducer {
	c := ss.info.Channel
	log := s.sessionLog(ss).With("owned", "relay")
	// A relay delivers in bursts (an HLS input arrives a provider segment
	// at a time; ffmpeg encodes it at many times real time) and starts
	// from the input's backlog. Publishing at real time from a reserve of
	// at least two segments turns bursts into a steady playlist, and the
	// backlog primes the channel's stability reserve.
	tl := newOwnedTimeline(ss.info.ID, log, nil, max(s.stabilityReserve(c), 2*cut), s.slateFor(c))
	policy := s.latencyPolicy()
	tl.windowSpan, tl.startBehind = policy.PlaylistWindow(), policy.TargetLatency()
	// Ether cut these segments, so their media time is made the session's:
	// a dropped opening cut or a restarted producer must not leave the
	// first published segment's media seconds away from its playlist place.
	tl.rebaseMedia = true
	output := liveRelayInfo(info, dec)
	container := "ts"
	if dec.Container == transcode.ContainerFMP4 {
		container = "fmp4"
	}
	tl.setHint(slateProfileFromInfo(c.ID, &output, container))
	target := relayTargetFloor(cut)
	if dec.VideoCopy {
		if keyframeRelayOpening(info) {
			target = s.relayCopyTarget(ss, info, cut)
		} else if info.Container == "hls" {
			h, _ := s.inputHealth(ss)
			target = max(target, hlsCopyTarget(h, cut))
		}
	}
	tl.expectStart(2, target)
	tl.startMinMedia = 2 * cut
	tl.startMedia = max(2*cut, 4*time.Second)
	tl.startWait = relayStartWait
	// Chrome's native HLS player (Vela web on a plain-http origin, a bare
	// <video>) fails a live playlist that first lists fewer than three
	// segments (DEMUXER_ERROR_COULD_NOT_PARSE, "Segment queue never had any
	// data"), however soon it grows; RFC 8216 likewise starts a live client
	// three target durations from the end. A relay racing through an HLS
	// input's backlog has three in hand within moments, so its first
	// playlist waits for them, even when one long copy GOP already covers
	// the startup media. A real-time producer keeps the bounds above.
	tl.startAheadSegs = browserOpeningSegments
	keyframeOpening := keyframeRelayOpening(info)
	if keyframeOpening {
		tl.startMinMedia, tl.startMedia = 0, 0
		tl.startSegs, tl.startAheadSegs = 1, 0
		tl.startBurstSegments = browserOpeningSegments
		if caps.Protocol == "vela" && dec.Container == transcode.ContainerFMP4 {
			// The short keyframe-aligned opening fragments can add up
			// to less than one normal cut. Give Vela one cut's worth
			// of media before placing it at the live edge.
			tl.startMinMedia, tl.startMedia = cut, cut
		}
	}
	p := &relayProducer{s: s, tl: tl, log: log, caps: caps, info: info, dec: dec, cut: cut, copyFirst: ss.copyFirst}
	p.updateOutputDeadline(info, dec, false)
	p.bind(ss)
	tl.producing = p.producing.Load
	tl.inputHealth = func() (UpstreamHealth, bool) { return p.s.inputHealth(p.sess.Load()) }
	p.ingest = newHLSIngest(tl, nil, log, 0, 2)
	p.ingest.live = true
	p.ingest.ownTarget = keyframeRelayOpening(info)
	p.ingest.accept = p.accept
	p.ingest.split = p.split
	p.ingest.copyFits = p.copyFits
	p.ingest.skipOverlong = ss.copyFirst
	return p
}

func keyframeRelayOpening(info core.MediaInfo) bool {
	return info.Container == "mpegts" && info.Video() != nil
}

func browserRelayStartup(caps core.ClientCaps) bool {
	return caps.NativeBrowserLiveHLS || strings.EqualFold(caps.Product, "Plex Web")
}

func (p *relayProducer) updateOutputDeadline(info core.MediaInfo, dec core.Decision, retainCopyInput bool) {
	guardEncoded := p.caps.Protocol == "vela" && dec.EncodesVideo(info) && !browserRelayStartup(p.caps)
	holdCopyCut := dec.Container == transcode.ContainerFMP4 && !p.copyFirst && (dec.VideoCopy || retainCopyInput)
	p.tl.setRelayOutputDeadline(guardEncoded, dec.VideoCopy, holdCopyCut)
}

// runRelay starts publishing; the lease's release stops the producer.
func (s *Service) runRelay(ss *session, p *relayProducer) *ownedLease {
	base := ss.ctx
	if base == nil {
		base = s.serviceContext()
	}
	runCtx, stop := context.WithCancel(base)
	s.enableOwnedTimeshift(p.tl, ss.info.Channel)
	p.tl.stopRecovery = stop
	if p.tl.guardOutputDeadline || p.dec.VideoCopy {
		p.tl.warmSlate()
	}
	closeProducer := sync.OnceFunc(p.close)
	go p.tl.run(runCtx)
	go func() {
		p.run(runCtx)
		closeProducer()
	}()
	return &ownedLease{tl: p.tl, relay: p, provider: p.servingProvider, release: func() {
		stop()
		closeProducer()
	}}
}

// start keeps the previous producer until its replacement is ready, unless
// the transcode limit requires releasing its slot to start the replacement.
// newFormat joins the input at the oldest buffered keyframe of its current
// format. discard drops queued media from the previous producer.
func (p *relayProducer) start(ctx context.Context, info core.MediaInfo, dec core.Decision, cut time.Duration, newFormat, discard bool) error {
	p.launchMu.Lock()
	defer p.launchMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return core.ErrNotFound
	}

	id, hls, cancel, err := p.launch(ctx, info, dec, cut, newFormat)
	if errors.Is(err, transcode.ErrTooManyTranscodes) && ctx.Err() == nil && p.retireForReplacement() {
		id, hls, cancel, err = p.launch(ctx, info, dec, cut, newFormat)
	}
	if err != nil {
		return err
	}
	if err := p.adopt(id, hls, cancel, info, dec, cut, discard); err != nil {
		return err
	}
	if g := p.s.sessionGrant(p.sess.Load()); g != nil {
		p.provider.set(g.provider)
	}
	return nil
}

func (p *relayProducer) retireForReplacement() bool {
	p.mu.Lock()
	old, stop := p.hls, p.cancel
	if old == nil {
		p.mu.Unlock()
		return false
	}
	p.rememberOpeningFailureLocked()
	p.hls, p.cancel = nil, nil
	hedge, overlap := p.hedge, p.overlap
	p.hedge, p.overlap = nil, nil
	p.mu.Unlock()

	stop()
	old.Close()
	hedge.close()
	overlap.close()
	return true
}

func (p *relayProducer) servingProvider() *providerChange {
	return steadyProvider(p.providerFeed.Load(), p.provider.current.Load())
}

// launch starts a relay session on the session's current input without
// making it the producer.
func (p *relayProducer) launch(ctx context.Context, info core.MediaInfo, dec core.Decision, cut time.Duration, newFormat bool) (string, core.HLSSession, context.CancelFunc, error) {
	return p.launchFrom(ctx, p.sess.Load(), info, dec, cut, newFormat)
}

func (p *relayProducer) launchFrom(ctx context.Context, ss *session, info core.MediaInfo, dec core.Decision, cut time.Duration, newFormat bool) (string, core.HLSSession, context.CancelFunc, error) {
	input, err := p.s.relayInput(ss)
	if newFormat {
		input, err = p.s.relayInputFormat(ss)
	}
	if err != nil {
		return "", nil, nil, err
	}
	p.mu.Lock()
	p.gen++
	id := "livetv-" + ss.info.ID
	if p.gen > 1 {
		id = fmt.Sprintf("livetv-%s-%d", ss.info.ID, p.gen)
	}
	p.mu.Unlock()
	// An HLS input on a reserve-trimmed grant starts at the reserve depth:
	// the relay races through that backlog and the timeline holds it.
	hlsInput := info.Container == "hls"
	backlog := hlsInput && !newFormat && p.s.stabilityReserve(ss.info.Channel) > 0
	if g := p.s.sessionGrant(ss); g != nil {
		g.ownedRelay.Store(true)
		backlog = backlog || g.renewalBacklog.Load() && !newFormat
	}
	if hlsInput {
		// FFmpeg cannot follow a provider's program change inside one run:
		// a new encoder's PIDs become new streams the run never mapped, so
		// it stops cutting (Pluto: "New video stream with index 4", then
		// slate). The relay ends each run's playlist at the next
		// discontinuity; the session's next run resumes exactly there.
		if g := p.s.sessionGrant(ss); g != nil {
			g.splitPrograms.Store(true)
		}
	}
	hls, cancel, err := p.s.startOwnedHLS(ctx, ss, core.HLSRequest{
		SessionID: id, InputURL: input, LiveInput: true, OwnedRelay: true, LiveFromBacklog: backlog,
		LiveEndOnEOF: hlsInput, Info: info, Decision: dec, SegmentDuration: cut, MultiviewGroup: ss.caps.MultiviewGroup,
		LiveKeyframeInput:   keyframeRelayOpening(info),
		LiveKeyframeOpening: id == "livetv-"+ss.info.ID && keyframeRelayOpening(info),
		RelayCopyChunks:     p.usesRelayCopyChunks(info, dec),
	})
	return id, hls, cancel, err
}

func (p *relayProducer) usesRelayCopyChunks(info core.MediaInfo, dec core.Decision) bool {
	return !p.copyFirst && info.Video() != nil && info.Container == "hls" &&
		dec.VideoCopy && dec.Container == transcode.ContainerFMP4 && !dec.ConvertDolbyVision
}

// adopt makes a started relay session the producer. Its first segment is
// spliced in with a discontinuity unless it is the first producer. A
// planned splice keeps old media already queued on the timeline.
func (p *relayProducer) adopt(id string, hls core.HLSSession, cancel context.CancelFunc, info core.MediaInfo, dec core.Decision, cut time.Duration, discard bool) error {
	return p.adoptRelay(id, hls, cancel, info, dec, cut, discard, false)
}

func (p *relayProducer) adoptRelay(id string, hls core.HLSSession, cancel context.CancelFunc, info core.MediaInfo, dec core.Decision, cut time.Duration, discard, retainCopyInput bool) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		cancel()
		hls.Close()
		return core.ErrNotFound
	}
	old, oldCancel := p.hls, p.cancel
	steady := p.steady
	p.steady = nil
	p.providerFeed.Store(nil)
	p.rememberOpeningFailureLocked()
	p.hls, p.cancel, p.info, p.dec, p.cut = hls, cancel, info, dec, cut
	p.escalated = p.escalated || retainCopyInput
	p.retainingCopy = retainCopyInput
	p.reformat = nil
	p.openedMedia, p.droppedSkewed = false, 0
	p.startedAt = time.Now()
	p.tl.producerStarted(p.startedAt)
	p.updateOutputDeadline(info, dec, retainCopyInput)
	origin := &localRelayOrigin{hls: hls, name: id}
	if p.ingest.origin == nil {
		p.ingest.origin = origin
	} else {
		p.ingest.rebase(origin)
		if discard {
			p.tl.splice(true)
		}
	}
	p.mu.Unlock()
	if old != nil && !retainCopyInput {
		oldCancel()
		closeReplaced(old)
	}
	if steady != nil {
		steady.Close()
	}
	p.log.Info("owned relay producer started", "producer", id, "video_copy", dec.VideoCopy, "audio_copy", dec.AudioCopy, "container", dec.Container, "video_codec", dec.VideoCodec)
	return nil
}

// replacedCloseWait is how long a new producer waits for the end of the old one.
const replacedCloseWait = 250 * time.Millisecond

// closeReplaced ends a producer whose place is taken. Its ffmpeg can hang for seconds
// in a write to a disk that stands still, and can't be ended before that is through;
// a viewer who waits for the first picture of the new one doesn't wait for it.
func closeReplaced(old core.HLSSession) {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = old.Close()
	}()
	timer := time.NewTimer(replacedCloseWait)
	defer timer.Stop()
	select {
	case <-ended:
	case <-timer.C:
	}
}

func (p *relayProducer) close() {
	p.noteRelayEnd()
	p.mu.Lock()
	p.closed = true
	hls, cancel := p.hls, p.cancel
	p.rememberOpeningFailureLocked()
	p.hls, p.cancel = nil, nil
	hedge, overlap := p.hedge, p.overlap
	p.hedge, p.overlap = nil, nil
	steady, ready := p.steady, p.steadyReady
	p.steady, p.steadyReady = nil, nil
	p.mu.Unlock()
	hedge.close()
	overlap.close()
	for _, f := range []SteadyFeed{steady, ready} {
		if f != nil {
			f.Close()
		}
	}
	if cancel != nil {
		cancel()
	}
	if hls != nil {
		hls.Close()
	}
}

// split cuts a segment that would round above the playlist's fixed target
// at its inner keyframes. A reconnect splice leaves irregular keyframe
// spacing, so a copy cut can land up to a GOP late.
func (p *relayProducer) split(seg *ownedSegment) []*ownedSegment {
	limit := p.tl.targetDuration()
	if limit <= 0 {
		limit = p.cut
	}
	if seg.ext != "ts" || segmentHLSTarget(seg.dur) <= limit {
		return []*ownedSegment{seg}
	}
	parts := splitTS(seg.data, limit)
	if len(parts) < 2 {
		return []*ownedSegment{seg}
	}
	out := make([]*ownedSegment, 0, len(parts))
	for i, data := range parts {
		part := *seg
		part.data = data
		part.disc = seg.disc && i == 0
		part.dur = seg.dur / time.Duration(len(parts))
		if span, ok := tsVideoSpan(data); ok {
			part.dur = span
		}
		out = append(out, &part)
	}
	p.log.Info("owned relay split an overlong segment at its keyframes", "duration", seg.dur, "parts", len(out), "target", limit)
	return out
}

const (
	openingAVSkewLimit  = 350 * time.Millisecond
	maxOpeningSkewDrops = 2
)

// openingSkewReason checks a producer's opening segment before publication so
// an unaligned first segment (missing audio/video, non-keyframe start, or
// large A/V PTS skew from staggered/demuxed inputs) is held off the playlist.
func (p *relayProducer) openingSkewReason(seg *ownedSegment, dropped int, retainingCopy bool) string {
	var a avAlignment
	switch seg.ext {
	case "ts":
		a = tsOpeningAVAlignment(seg.data)
	case "m4s":
		if seg.mapRes != "" && p.tl != nil {
			if r, ok := p.tl.resource(seg.mapRes); ok {
				a = fmp4OpeningAVAlignment(r.data, seg.data)
			}
		}
	}
	if !a.known {
		return ""
	}
	if !a.hasVideo {
		return "missing video"
	}
	// At an exact splice, a late audio track must not erase the first
	// video fragments. The picture still needs a decodable opening.
	if !a.hasAudio && !retainingCopy {
		limit := maxOpeningSkewDrops
		if p.s == nil {
			limit = 1
		} else if h, ok := p.s.inputHealth(p.sess.Load()); !ok || h.Kind != "hls" {
			limit = 1
		}
		if dropped < limit {
			return "missing audio"
		}
		return ""
	}
	if !a.videoKeyOpen {
		return "non-keyframe opening"
	}
	if !retainingCopy && a.skew > openingAVSkewLimit {
		return fmt.Sprintf("a/v skew %s", a.skew.Round(time.Millisecond))
	}
	return ""
}

// relayCopyCadence estimates the longest cut from the current input. HLS
// provider segments can span several GOPs, so use the provider cadence once
// a real relay cut indicates that the muxer is following those boundaries.
func relayCopyCadence(h UpstreamHealth, cutDur time.Duration) time.Duration {
	if h.Kind == "hls" && (cutDur <= 0 || cutDur+500*time.Millisecond < h.copyTypicalCadence) {
		return 0
	}
	// Bound speculative delay and target inflation. Actual opening cuts
	// also contribute to the target.
	return min(h.copyCadence, 2*relayStartWait)
}

// HLS arrives in bursts at the provider's segment cadence. A short first
// relay cut can come from the initial backlog even when later cuts follow
// that longer cadence. Budget for it before publishing the fixed target.
func hlsCopyTarget(h UpstreamHealth, cut time.Duration) time.Duration {
	if h.Kind != "hls" || h.copyTypicalCadence <= cut {
		return cut
	}
	// Provider durations can be nominal while the muxed cut includes
	// an extra frame. Leave room for that before rounding up.
	cadence := min(h.copyCadence+100*time.Millisecond, relayCopyTargetLimit)
	return time.Duration((cadence+time.Second-1)/time.Second) * time.Second
}

// accept vets codec, picture integrity and the HLS target before a cut airs.
func (p *relayProducer) accept(seg *ownedSegment) bool {
	if seg.format.mislabeled {
		// A copy remux declares the codec it started with; after a source
		// codec change its PMT lies about the payload. Drop it and reopen.
		p.mu.Lock()
		f := seg.format
		p.reformat = &f
		p.mu.Unlock()
		if p.log != nil {
			p.log.Warn("owned relay output no longer matches its declared codecs", "payload", seg.format.String())
		}
		return false
	}
	p.mu.Lock()
	copyMode := p.dec.VideoCopy && !p.escalated
	cut := p.cut
	opened := p.openedMedia
	retainingCopy := p.retainingCopy
	dropped := p.droppedSkewed
	p.mu.Unlock()
	if !opened && dropped < maxOpeningSkewDrops {
		if reason := p.openingSkewReason(seg, dropped, retainingCopy); reason != "" {
			p.mu.Lock()
			p.droppedSkewed++
			n := p.droppedSkewed
			p.mu.Unlock()
			if p.log != nil {
				p.log.Warn("owned relay dropped unaligned opening segment", "reason", reason, "duration", seg.dur, "dropped", n)
			}
			return false
		}
	}
	if copyMode && !p.copyFirst && seg.ext == "ts" && !p.damaged.Load() && damageCheckable(seg.format) && p.s != nil {
		if damaged, detail := p.s.segmentDamaged(seg.data); damaged {
			// A connection can join mid-GOP, ahead of the parameter sets.
			// Give subsequent opening cuts a chance before escalating.
			if p.ingest != nil && p.ingest.ownTarget && !opened && dropped < maxOpeningSkewDrops {
				p.mu.Lock()
				p.droppedSkewed++
				p.mu.Unlock()
				p.log.Warn("owned relay skipped a damaged opening segment", "detail", detail)
				return false
			}
			// Copy hands damaged pictures straight to the player, which drops
			// them (seconds of frozen picture). Keep this one off the
			// playlist; the producer switches to a re-encode that conceals.
			p.damaged.Store(true)
			if p.log != nil {
				p.log.Warn("owned relay copy segment carries input damage", "duration", seg.dur, "detail", detail)
			}
			return false
		}
	}
	if p.tl != nil {
		var cadence time.Duration
		if copyMode && p.s != nil && !p.tl.started() {
			h, _ := p.s.inputHealth(p.sess.Load())
			cadence = max(relayCopyCadence(h, seg.dur), hlsCopyTarget(h, cut))
		}
		if target, fits := p.tl.fitRelayCut(seg.dur, cadence); !fits {
			if p.log != nil {
				p.log.Warn("owned relay dropped a segment that exceeds the fixed target", "duration", seg.dur, "target", target)
			}
			return false
		}
	}
	p.mu.Lock()
	p.openedMedia = true
	p.mu.Unlock()
	return true
}

// copyFits reserves the target for the entire cut before its parts can
// publish. One indivisible part sends the original whole cut to the encoder.
func (p *relayProducer) copyFits(parts []*ownedSegment) bool {
	p.mu.Lock()
	copyMode := p.dec.VideoCopy
	cut := p.cut
	p.mu.Unlock()
	if !copyMode {
		return true
	}
	var longest time.Duration
	for _, part := range parts {
		longest = max(longest, part.dur)
	}
	h, _ := p.s.inputHealth(p.sess.Load())
	_, fits := p.tl.fitRelayCut(longest, max(relayCopyCadence(h, longest), hlsCopyTarget(h, cut)))
	return fits
}

// openingFailure also checks the active encoder while the run loop is
// blocked waiting for its playlist. The tune deadline can expire during
// FFmpeg's internal recovery delay.
func (p *relayProducer) openingFailure() (error, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	argumentFailure := p.rememberOpeningFailureLocked()
	return p.firstExit, argumentFailure
}

func (p *relayProducer) rememberOpeningFailureLocked() bool {
	if hls, ok := p.hls.(interface{ RelayOpeningFailure() (error, bool) }); ok {
		err, argumentFailure := hls.RelayOpeningFailure()
		if p.firstExit == nil {
			p.firstExit = err
		}
		return argumentFailure
	}
	return false
}

func (p *relayProducer) run(ctx context.Context) {
	warmed := false
	allowCopyFallback := !p.copyFirst
	failures := 0
	var flowing time.Time // since when provider data has arrived without a pause
	var overlong *overlongRelayCut
	var renewAfter, copyRetryAt time.Time
	for sleepCtx(ctx, 100*time.Millisecond) {
		inputSession := p.sess.Load()
		if now := p.s.clockNow(); p.tl.started() && !now.Before(renewAfter) &&
			p.s.healthGrant(inputSession).needsStreamRenewal(now) {
			p.mu.Lock()
			onSteady := p.steady != nil
			p.mu.Unlock()
			if !onSteady {
				inputSession.mu.Lock()
				c, src := inputSession.info.Channel, inputSession.inputSource
				inputSession.mu.Unlock()
				err := p.switchSource(ctx, inputSession, c, src, false)
				renewAfter = p.s.clockNow().Add(streamRenewRetry)
				if err == nil {
					overlong, failures, copyRetryAt = nil, 0, time.Time{}
					continue
				}
				p.log.Warn("owned relay stream renewal failed", Diagnose("source_resolve", err).LogAttrs()...)
			}
		}
		if overlong != nil {
			if p.reencodeFromCut(ctx, overlong) {
				overlong = nil
			} else if h, ok := p.s.inputHealth(p.sess.Load()); ok && h.Failed {
				// A retained cut cannot keep the relay on a dead provider.
				overlong = nil
				p.recover(ctx, "input failed")
			} else if !sleepCtx(ctx, time.Second) {
				return
			}
			continue
		}
		p.mu.Lock()
		in := p.ingest
		startedAt := p.startedAt
		waitingForCut := p.retainingCopy && !p.openedMedia && time.Since(startedAt) < 15*time.Second
		p.mu.Unlock()
		var progress bool
		var err error
		if waitingForCut {
			// Keep checking credential renewal during replacement startup.
			poll, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			progress, err = in.step(poll)
			timedOut := poll.Err() == context.DeadlineExceeded
			cancel()
			if timedOut && !progress {
				continue
			}
		} else {
			progress, err = in.step(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, transcode.ErrTooManyTranscodes) && !p.tl.started() {
			// Retry admission on this producer within the tune budget.
			// Replacing its grant would discard the buffered input.
			p.openingBusy.Store(true)
			continue
		}
		p.openingBusy.Store(false)
		if err != nil && !p.tl.started() {
			first, argumentFailure := p.openingFailure()
			if argumentFailure && errors.Is(err, errOriginEnded) && !p.tl.hasPending() {
				p.log.Warn("owned relay recovery stopped", "reason", "encoder rejected its arguments", "opening_error", first)
				// The tune can try the next configured input. Re-granting
				// this input would reset FFmpeg's fallback and retry the
				// rejected command.
				p.tl.fail(ownedStartError("source_unavailable", nil, first))
				return
			}
		}
		now := time.Now()
		if progress {
			failures = 0
			p.mu.Lock()
			p.progress = now
			p.mu.Unlock()
		}
		if errors.As(err, &overlong) {
			// Retain the cut across encoder admission retries, even when
			// the copy muxer's playlist slides past its original position.
			p.tl.producerChanging()
			continue
		}
		if allowCopyFallback && err == nil && !now.Before(copyRetryAt) && p.tl.started() {
			if cut := p.openCopyCut(p.tl.targetDuration()); cut != nil {
				if p.reencodeFromCut(ctx, cut) {
					p.tl.producerChanging()
					continue
				}
				copyRetryAt = time.Now().Add(time.Second)
			}
		}
		if !warmed && p.tl.started() {
			warmed = true
			p.tl.warmSlate()
		}
		if err != nil {
			failures++
		}
		if p.takeSteady() {
			failures = 0
			continue
		}
		p.mu.Lock()
		onSteady := p.steady != nil
		p.mu.Unlock()
		if onSteady {
			// Steady owns recovery now (its ladder and reconnect screen);
			// the deadline and slate still guard this timeline. Only a
			// feed that ended outright brings the relay back.
			if errors.Is(err, errOriginEnded) || failures >= 15 {
				if errors.Is(err, errOriginEnded) {
					p.tl.noteInputFailure()
				}
				p.recover(ctx, "steady feed ended")
			}
			continue
		}
		if runs := p.tl.slateRunCount(); runs > p.slateRuns {
			p.slateRuns = runs
			if p.churn(now) {
				p.wantSteady(ctx, "stall")
			}
		}
		ss := p.sess.Load()
		var input *hlsInput
		g := p.s.sessionGrant(ss)
		if g != nil && g.splitPrograms.Load() {
			input = g.hlsIfAny()
		}
		if err == errOriginEnded && input != nil {
			p.dropHedge()
			if input.advanceProgram() {
				failures = 0
				p.restartProgram(ctx)
				continue
			}
		}
		programEnding := input != nil && input.programEnding()
		if !programEnding && errors.Is(err, errOriginEnded) {
			p.tl.noteInputFailure()
		}
		h, healthy := p.s.inputHealth(ss)
		if healthy && h.FormatGeneration != 0 {
			switch {
			case p.formatGen == 0:
				p.formatGen = h.FormatGeneration
			case h.FormatGeneration != p.formatGen:
				p.formatGen = h.FormatGeneration
				// Off the loop: this producer keeps ingesting meanwhile.
				go p.startOverlap(ctx)
			}
		}
		p.expireOverlap()
		if healthy && !h.Stalled && !h.Failed && h.DataAge < 2*time.Second {
			if flowing.IsZero() {
				flowing = now
			}
		} else {
			flowing = time.Time{}
		}
		p.mu.Lock()
		last, escalated, copyMode := p.progress, p.escalated, p.dec.VideoCopy
		mediaTimedCopy := p.usesRelayCopyChunks(p.info, p.dec)
		reformat, reopened := p.reformat, p.reopened
		cut, droppedSkewed := p.cut, p.droppedSkewed
		p.mu.Unlock()
		td := p.tl.targetDuration()
		if td <= 0 {
			td = relayTargetFloor(cut)
		}
		started := p.tl.started()
		// A new producer gets ffmpeg's start-up time before the deadline
		// applies to it; afterwards the deadline is one target duration.
		// While the first playlist is still held for startup depth, allow
		// the startup wait budget before treating a slow second segment as
		// keyframe starvation or a stalled producer.
		limit, from, cold := td, last, last.Before(startedAt)
		if cold {
			from, limit = startedAt, 12*time.Second
		} else if !started {
			limit = max(limit, relayStartWait)
		}
		since := now.Sub(from)
		// Keyframe starvation: input has kept arriving for this long
		// without a copy segment being cut. A cold start gets the tune
		// budget; a running stream a second past the target (sized from
		// the longest segment seen, so a healthy GOP never reaches it,
		// and measured from when input resumed, so a source returning
		// from a stall first gets to its next keyframe).
		starvedFor := time.Duration(0)
		if !flowing.IsZero() {
			starvedFor = now.Sub(later(from, flowing))
		}
		// Before the first publication no cadence is known: the target
		// stands in for the last segment.
		// A segment is cut at the first keyframe past the target, so a
		// healthy cut can run longer than the last segment (a 1.6 s GOP
		// with a 2 s target alternates 1.6 s and 3.2 s): never size the
		// starvation window below the target.
		lastDur := max(p.tl.lastSegmentDuration(), td)
		skewSlack := time.Duration(droppedSkewed) * max(cut, 2*time.Second)
		starveLimit := lastDur + time.Second
		hedgeDelay := max(cut, 2*time.Second) + time.Second + skewSlack
		if cold {
			starveLimit = max(relayStartWait, 2*cut+2*time.Second) + skewSlack
			if copyMode && healthy {
				cadence := relayCopyCadence(h, cut)
				// An input may need two keyframes before it has a
				// measurement. Let it finish the first cut before hedging.
				if cadence == 0 {
					cadence = relayStartWait - time.Second
				}
				hedgeDelay = max(hedgeDelay, cadence+time.Second+skewSlack)
				starveLimit = max(starveLimit, hedgeDelay+time.Second)
			}
		} else if !started {
			starveLimit = max(starveLimit, relayStartWait, relayCopyCadence(h, lastDur)+time.Second)
		}
		starving := !programEnding && copyMode && !cold && started && !escalated && starvedFor > lastDur+500*time.Millisecond
		p.producing.Store(!cold && !flowing.IsZero() && !starving)
		if h := p.hedgeState(); h != nil {
			switch {
			case programEnding || !cold || escalated:
				p.dropHedge()
			case hedgeCut(ctx, h):
				p.adoptHedge(h)
				continue
			}
		} else if allowCopyFallback && !programEnding && copyMode && cold && !escalated && !flowing.IsZero() && now.Sub(later(startedAt, flowing)) > hedgeDelay {
			p.startHedge(ctx)
		}
		ended := errors.Is(err, errOriginEnded) || failures >= 15
		switch {
		case g.copyInputFailingOver():
			p.recover(ctx, "shared input switching to a backup")
		case p.copyFirst && healthy && h.Failed && p.hasBackup():
			g.notifyCopyInputFailover()
			p.recover(ctx, "input failed")
		case reformat != nil && now.Sub(reopened) > 10*time.Second:
			p.reopen(ctx, *reformat)
			if p.churn(now) {
				p.wantSteady(ctx, "format")
			}
		case ended:
			p.recover(ctx, "relay ended")
		case programEnding:
			// Give the old producer time to reload the ended playlist
			// and flush its last segment. A stuck drain needs a fresh
			// grant because this one still serves the ended playlist.
			if since > limit+2*td {
				p.recover(ctx, "program drain stalled")
			}
		case healthy && h.Failed && !cold:
			// The tap gave up on this source: fail over now, not after
			// the deadline (a healthy backup should show within ~3 s).
			p.recover(ctx, "input failed")
		case healthy && h.Stalled && !cold && since > p.tl.lastSegmentDuration() && p.tl.depth() < td && p.hasBackup():
			// The tap's same-source reconnects already run; with a backup
			// at hand the next rung starts now, while the client still
			// plays its buffer, not after the deadline.
			g.notifyCopyInputFailover()
			p.recover(ctx, "input stalled, backup available")
		case allowCopyFallback && copyMode && !escalated && p.damaged.Load():
			// Re-encode at once (it conceals); Steady takes over when it
			// has capacity, sharing one encode across viewers.
			p.noteRelayEscalation("damage", 0)
			p.wantSteady(ctx, "damage")
			p.escalate(ctx, "input damage: re-encoding conceals it")
		case allowCopyFallback && copyMode && !escalated && !mediaTimedCopy && starvedFor > starveLimit:
			// Copy cannot cut where the source has no keyframe (lost,
			// or a GOP far longer than the target). Re-encode, which
			// cuts on its own keyframes.
			gap := max(starvedFor, lastDur)
			if h.Kind == "ts" {
				// Use the tap's media clock for TS. The watchdog's elapsed
				// time between cuts also includes muxer and delivery delays.
				gap = h.copyCadence
			}
			p.noteRelayEscalation("keyframe", gap)
			p.wantSteady(ctx, "keyframe")
			p.escalate(ctx, "copy cannot cut segments from this source")
		case since > limit:
			switch {
			case healthy && h.Failed:
				p.recover(ctx, "input failed")
			case p.tl.depth() >= td:
				// The reserve still covers the client; ffmpeg's own input
				// retries (and the tap's reconnects) get that long.
			case healthy && h.Kind == "ts" && !h.Failed:
				// The tap is reconnecting the same source underneath this
				// ffmpeg and splices it back in (no EOF, continuous
				// timestamps). Re-granting would close the tap mid-reconnect
				// and throw its reserve away; slate covers the gap, and only
				// InputFailed (or a backup above) moves on.
			case since > limit+2*td:
				// The tap reconnects the same source while slate covers;
				// fall through when that takes too long.
				p.recover(ctx, "no segment")
			}
		}
	}
}

// reencodeDecision is the current source converted: video re-encoded (cut
// on its own keyframes), in the producer's container.
func (p *relayProducer) reencodeDecision() (core.Decision, bool) {
	p.mu.Lock()
	info, dec := p.info, p.dec
	p.mu.Unlock()
	next := p.s.transcoder().Decide(info, p.caps, liveAudioOptions(info, p.caps))
	if next.VideoCopy {
		return next, false
	}
	next.Container = dec.Container
	return next, true
}

type relayHedge struct {
	id     string
	hls    core.HLSSession
	cancel context.CancelFunc
	dec    core.Decision
	info   core.MediaInfo
	at     time.Time
}

func (h *relayHedge) close() {
	if h != nil {
		h.cancel()
		h.hls.Close()
	}
}

// startHedge starts a re-encode beside a copy producer that has not cut
// its first segment: a source GOP longer than the tune budget would
// otherwise hold the first picture back until its second keyframe.
func (p *relayProducer) startHedge(ctx context.Context) {
	next, ok := p.reencodeDecision()
	if !ok {
		return
	}
	p.mu.Lock()
	info := p.info
	p.mu.Unlock()
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	id, hls, hcancel, err := p.launch(sctx, info, next, p.s.latencyPolicy().SegmentDuration(), false)
	if err != nil {
		p.log.Warn("owned relay could not hedge a slow copy start", Diagnose("relay_hedge", err).LogAttrs()...)
		return
	}
	p.mu.Lock()
	if p.closed || p.hedge != nil {
		p.mu.Unlock()
		hcancel()
		hls.Close()
		return
	}
	p.hedge = &relayHedge{id: id, hls: hls, cancel: hcancel, dec: next}
	p.mu.Unlock()
	p.log.Info("owned relay hedging a slow copy start with a re-encode", "producer", id)
}

func (p *relayProducer) hedgeState() *relayHedge {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hedge
}

func (p *relayProducer) dropHedge() {
	p.mu.Lock()
	h := p.hedge
	p.hedge = nil
	p.mu.Unlock()
	h.close()
}

// adoptHedge makes a hedge that cut first the producer.
func (p *relayProducer) adoptHedge(h *relayHedge) {
	p.mu.Lock()
	if p.hedge != h {
		p.mu.Unlock()
		return
	}
	p.hedge = nil
	p.escalated = true
	info := p.info
	p.mu.Unlock()
	p.noteRelayEscalation("keyframe", 0)
	p.log.Warn("owned relay switching producer to re-encode", "reason", "the re-encode cut first")
	if err := p.adopt(h.id, h.hls, h.cancel, info, h.dec, p.s.latencyPolicy().SegmentDuration(), true); err != nil {
		h.close()
	}
}

func hedgeCut(ctx context.Context, h *relayHedge) bool {
	body, _, err := (&localRelayOrigin{hls: h.hls}).media(ctx)
	if err != nil {
		return false
	}
	m, ok := parseMediaPlaylist(body, nil)
	return ok && len(m.segments) > 0
}

// reopen restarts the producer on the same input, from its new format,
// after the source changed codecs, deciding again for the new audio.
func (p *relayProducer) reopen(ctx context.Context, f mediaFormat) {
	p.mu.Lock()
	p.reopened = time.Now()
	cut := p.cut
	overlap := p.overlap
	p.overlap = nil
	p.mu.Unlock()
	info, dec := p.reopenPlan(f)
	if overlap == nil {
		// No program change at the tap: a codec switch only this relay
		// saw, which the source's history must still count.
		ss := p.sess.Load()
		ss.mu.Lock()
		c, src := ss.info.Channel, ss.inputSource
		ss.mu.Unlock()
		p.s.noteSourceEvidence(c.ID, src, SourceEvidence{FormatChanges: 1})
	}
	match := overlap != nil && overlap.dec.VideoCopy == dec.VideoCopy && overlap.dec.AudioCopy == dec.AudioCopy && (dec.AudioCopy || overlap.dec.AudioCodec == dec.AudioCodec)
	p.log.Warn("owned relay reopening for the source's new format", "format", f.String(), "audio_copy", dec.AudioCopy, "audio_codec", dec.AudioCodec, "overlapped", match)
	if overlap != nil {
		if match {
			// Started when the program changed: its first segment is
			// already cut, ready at the splice.
			if err := p.adopt(overlap.id, overlap.hls, overlap.cancel, info, overlap.dec, cut, true); err != nil {
				overlap.close()
			}
			return
		}
		overlap.close()
	}
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := p.start(sctx, info, dec, cut, true, true); err != nil {
		p.log.Warn("owned relay reopen failed", Diagnose("relay_reopen", err).LogAttrs()...)
		p.recover(ctx, "reopen failed")
	}
}

// reopenPlan is the producer's input and decision for the source's new
// format.
func (p *relayProducer) reopenPlan(f mediaFormat) (core.MediaInfo, core.Decision) {
	p.mu.Lock()
	info, prev := p.info, p.dec
	prevAudio := prev.AudioCodec
	if prev.AudioCopy {
		prevAudio = ""
		for _, a := range info.Streams {
			if a.Type == "audio" {
				prevAudio = a.Codec
				break
			}
		}
	}
	p.mu.Unlock()
	info.Streams = append([]core.StreamInfo(nil), info.Streams...)
	if len(f.audio) > 0 {
		for i := range info.Streams {
			if info.Streams[i].Type == "audio" {
				a := f.audio[0]
				info.Streams[i].Codec, info.Streams[i].CodecString, info.Streams[i].Profile = a.codec, "", ""
				info.Streams[i].Channels, info.Streams[i].SampleRate, info.Streams[i].ChannelLayout = a.channels, a.rate, ""
				break
			}
		}
	}
	dec, _, _ := p.s.relayPlan(p.sess.Load(), info)
	stereo := len(f.audio) > 0 && f.audio[0].channels > 0 && f.audio[0].channels <= 2
	surround := p.caps.SupportsAudio("ac3") || p.caps.SupportsAudio("eac3")
	if !prev.VideoCopy && prevAudio == "aac" && dec.AudioCopy && len(f.audio) > 0 && f.audio[0].codec != "aac" && (stereo || !surround) {
		// A converting relay already re-encodes its picture: keep its
		// sound AAC too, so the client meets a discontinuity but no
		// codec change (an Apple player's AAC->AC-3 renderer switch alone
		// freezes about a second). Only when AAC keeps every channel:
		// transcode's AAC is stereo, so a surround source the client can
		// play stays surround through the ordinary decision.
		caps := p.caps
		caps.AudioCodecs = []string{"aac"}
		next := p.s.transcoder().Decide(info, caps, liveAudioOptions(info, caps))
		if !next.AudioCopy && !next.VideoCopy {
			next.Container = prev.Container
			dec = next
		}
	}
	return info, dec
}

// startOverlap starts a producer on the input's new program as soon as the
// tap sees it change. It probes the new program first and decides as a
// reopen would (a stereo source on a converting relay keeps AAC; copy and
// a surround source the client plays keep the source audio), so when the old
// producer's first mislabeled segment arrives, the replacement's first
// segment is already cut.
func (p *relayProducer) startOverlap(ctx context.Context) {
	p.mu.Lock()
	cut, gen, busy, began := p.cut, p.gen, p.overlap != nil || p.closed, time.Now()
	p.mu.Unlock()
	if busy {
		return
	}
	var f mediaFormat
	if input, err := p.s.relayInputFormat(p.sess.Load()); err == nil {
		f = sniffInputFormat(ctx, input)
	}
	info, dec := p.reopenPlan(f)
	p.launchMu.Lock()
	defer p.launchMu.Unlock()
	p.mu.Lock()
	stale := p.closed || p.hls == nil || p.overlap != nil || p.gen != gen || p.reopened.After(began)
	p.mu.Unlock()
	if stale {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	id, hls, hcancel, err := p.launch(sctx, info, dec, cut, true)
	if err != nil {
		p.log.Warn("owned relay could not overlap a program change", Diagnose("relay_overlap", err).LogAttrs()...)
		return
	}
	p.mu.Lock()
	if p.closed || p.overlap != nil || p.reopened.After(began) {
		// Closed, raced, or the reopen already happened without it.
		p.mu.Unlock()
		hcancel()
		hls.Close()
		return
	}
	p.overlap = &relayHedge{id: id, hls: hls, cancel: hcancel, dec: dec, info: info, at: time.Now()}
	p.mu.Unlock()
	p.log.Info("owned relay started a producer on the input's new program", "producer", id, "format", f.String(), "audio_copy", dec.AudioCopy, "audio_codec", dec.AudioCodec)
}

// sniffInputFormat reads the start of the input's newest program (the tap
// holds it from its first keyframe, so it arrives at once) and describes its
// streams; an unknown format when that takes longer than a second.
func sniffInputFormat(ctx context.Context, input string) mediaFormat {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, input, nil)
	if err != nil {
		return mediaFormat{}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return mediaFormat{}
	}
	defer res.Body.Close()
	buf := make([]byte, 0, 512<<10)
	chunk := make([]byte, 64<<10)
	for len(buf) < cap(buf) {
		n, err := res.Body.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if f := inspectTS(buf[:len(buf)/tsPacket*tsPacket]); f.known && len(f.audio) > 0 && f.audio[0].channels > 0 {
			return f
		}
		if err != nil {
			break
		}
	}
	return inspectTS(buf[:len(buf)/tsPacket*tsPacket])
}

// expireOverlap retires an overlap that no codec change followed (a program
// change the old producer copes with, such as new PIDs).
func (p *relayProducer) expireOverlap() {
	p.mu.Lock()
	o := p.overlap
	if o == nil || time.Since(o.at) < 10*time.Second || p.reformat != nil {
		p.mu.Unlock()
		return
	}
	p.overlap = nil
	p.mu.Unlock()
	o.close()
}

// damageCheckable limits the per-segment decode check to pictures it can
// decode well inside a segment's time on one thread.
func damageCheckable(f mediaFormat) bool {
	switch f.video {
	case "h264", "mpeg2video":
		return f.width <= 1920 && f.height <= 1088
	case "hevc":
		return f.width > 0 && f.width <= 1920 && f.height <= 1088
	}
	return false
}

// segmentDamaged decodes one segment (one thread, errors only, bounded) and
// reports decoder or transport damage: corrupt or missing packets that a copy
// relay would otherwise pass to the player. Known benign demuxer/muxer
// diagnostics (such as repeated CMAF MOOV atoms) are ignored so healthy copy
// relays are not unnecessarily escalated to re-encode. A check that cannot
// finish in time reports no damage.
func (s *Service) segmentDamaged(data []byte) (bool, string) {
	ffmpeg := s.ffmpegPath()
	if ffmpeg == "" {
		return false, ""
	}
	ctx, cancel := context.WithTimeout(s.serviceContext(), 700*time.Millisecond)
	defer cancel()
	cmd := encguard.Guard(exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-v", "error", "-threads", "1", "-f", "mpegts", "-i", "pipe:0", "-f", "null", "-"))
	cmd.Stdin = bytes.NewReader(data)
	var scan segmentDamageScanner
	cmd.Stderr = &scan
	if err := cmd.Run(); err != nil && ctx.Err() != nil {
		return false, ""
	}
	return scan.result()
}

const segmentDamageSampleLimit = 200

type segmentDamageScanner struct {
	partial     []byte
	damageLines int
	prevIgnored bool
	firstSample string
}

func (s *segmentDamageScanner) Write(p []byte) (int, error) {
	rest := p
	for len(rest) > 0 {
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line := string(append(s.partial, rest[:i]...))
			s.partial = s.partial[:0]
			s.consumeLine(line)
			rest = rest[i+1:]
			continue
		}
		if len(s.partial) < 4<<10 {
			need := min(len(rest), (4<<10)-len(s.partial))
			s.partial = append(s.partial, rest[:need]...)
		}
		break
	}
	return len(p), nil
}

func (s *segmentDamageScanner) consumeLine(raw string) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return
	}
	lower := strings.ToLower(line)
	if strings.HasPrefix(lower, "last message repeated ") {
		if s.prevIgnored || s.damageLines == 0 {
			return
		}
		s.damageLines++
		return
	}
	if isBenignSegmentStderrLine(lower) {
		s.prevIgnored = true
		return
	}
	s.prevIgnored = false
	s.damageLines++
	if s.firstSample == "" {
		if len(line) > segmentDamageSampleLimit {
			line = textclip.Bytes(line, segmentDamageSampleLimit)
		}
		s.firstSample = line
	}
}

func (s *segmentDamageScanner) result() (bool, string) {
	if len(s.partial) > 0 {
		line := string(s.partial)
		s.partial = s.partial[:0]
		s.consumeLine(line)
	}
	return s.damageLines >= 2, s.firstSample
}

func classifySegmentDamageStderr(stderr string) (bool, string) {
	var scan segmentDamageScanner
	_, _ = scan.Write([]byte(stderr))
	return scan.result()
}

// isBenignSegmentStderrLine matches ffmpeg error-level diagnostics that appear
// on healthy live inputs rather than corrupt or dropped media packets.
func isBenignSegmentStderrLine(lower string) bool {
	switch {
	case strings.Contains(lower, "found duplicated moov atom"):
		// Repeated CMAF/fMP4 init boxes occur at normal live boundaries and
		// ffmpeg skips them cleanly without damaging decoded video.
		return true
	case strings.HasPrefix(lower, "libva info:"):
		return true
	case strings.Contains(lower, "timestamp discontinuity"):
		return true
	case strings.HasPrefix(lower, "[null @") && strings.Contains(lower, "non monotonically increasing dts"):
		return true
	default:
		return false
	}
}

func (p *relayProducer) hasBackup() bool {
	ss := p.sess.Load()
	ss.mu.Lock()
	c, cur := ss.info.Channel, ss.inputSource.ID
	ss.mu.Unlock()
	return len(p.s.orderedSourceCandidates(c, cur)) > 0
}

// escalate replaces a copy producer with a re-encode of the same input.
func (p *relayProducer) escalate(ctx context.Context, why string) {
	p.mu.Lock()
	if p.escalated {
		p.mu.Unlock()
		return
	}
	p.escalated = true
	info := p.info
	p.mu.Unlock()
	p.dropHedge()
	next, ok := p.reencodeDecision()
	if !ok {
		return
	}
	p.log.Warn("owned relay switching producer to re-encode", "reason", why)
	p.tl.producerChanging()
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cut := min(p.tl.targetDuration(), p.s.latencyPolicy().SegmentDuration())
	if cut <= 0 {
		cut = p.s.latencyPolicy().SegmentDuration()
	}
	if err := p.start(sctx, info, next, cut, false, false); err != nil {
		p.log.Warn("owned relay re-encode producer failed", Diagnose("relay_escalate", err).LogAttrs()...)
		p.recover(ctx, "re-encode start failed")
	}
}

func (p *relayProducer) restartProgram(ctx context.Context) {
	p.mu.Lock()
	info, dec, cut := p.info, p.dec, p.cut
	p.mu.Unlock()
	p.log.Info("owned relay restarting live encoder", "reason", "program change")
	p.tl.producerChanging()
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := p.start(sctx, info, dec, cut, false, false); err != nil && ctx.Err() == nil {
		p.log.Warn("owned relay program restart failed", Diagnose("relay_program_restart", err).LogAttrs()...)
		p.recover(ctx, "program restart failed")
	}
}

// recover restarts the relay on the next source in the channel's health
// order, or on the same one when it is the only source.
func (p *relayProducer) recover(ctx context.Context, why string) {
	ss := p.sess.Load()
	ss.mu.Lock()
	c, cur := ss.info.Channel, ss.inputSource
	ss.mu.Unlock()
	for _, configured := range c.StreamSources {
		if configured.ID == cur.ID {
			// The active input holds its resolved URL. Start from the
			// configured source so a stream opener can issue a fresh one.
			cur = configured
			break
		}
	}
	candidates := append(p.s.orderedSourceCandidates(c, cur.ID), cur)
	if why == "relay ended" || p.s.healthGrant(ss).needsStreamRenewal(p.s.clockNow()) {
		// The local muxer can end while the provider is still available.
		// Reopen the selected feed before probing unrelated backups.
		candidates = append([]StreamSource{cur}, candidates[:len(candidates)-1]...)
	}
	p.log.Warn("owned relay recovering", "reason", why, "input", cur.ID, "candidates", len(candidates))
	for _, src := range candidates {
		if ctx.Err() != nil {
			return
		}
		if err := p.switchSource(ctx, ss, c, src, src.ID != cur.ID); err != nil {
			if !errors.Is(err, context.Canceled) {
				p.s.recordSourceHealth(c.ID, src, err, false)
			}
			p.log.Warn("owned relay source unavailable", append(Diagnose("relay_failover", err).LogAttrs(), "input", src.ID)...)
			continue
		}
		if src.ID != cur.ID {
			p.s.recordSourceHealth(c.ID, cur, errOriginStalled, false)
			p.s.emitSourceFailover(c, cur.ID, src.ID, why, "relay")
			p.log.Warn("owned relay switched source", append([]any{"from", cur.ID, "to", src.ID}, p.s.duplicateFailoverLogAttrs(c, cur, src)...)...)
		}
		return
	}
	// Nothing opened: slate continues; the next deadline tries again.
	p.mu.Lock()
	p.startedAt = time.Now()
	p.mu.Unlock()
	sleepCtx(ctx, time.Second)
}

func (s *Service) resolveSessionSource(ctx context.Context, ss *session, c Channel, src *StreamSource) (raw string, rawHdrs map[string]string, hdrs http.Header, err error) {
	ss.mu.Lock()
	direct := ss.direct
	ss.mu.Unlock()
	if direct != nil {
		dURL, dRawHdrs, dHdrs, _, dGen, dInvalid, _ := direct.current()
		if dInvalid || !validHTTP(dURL) {
			dURL, dRawHdrs, dHdrs, _, err = direct.refresh(ctx, dGen)
			if err != nil {
				return "", nil, nil, err
			}
		}
		return dURL, dRawHdrs, dHdrs, nil
	}
	raw, hdrs, err = s.resolveStreamSource(ctx, c, src)
	return raw, src.Headers, hdrs, err
}

func (p *relayProducer) switchSource(ctx context.Context, ss *session, c Channel, src StreamSource, probe bool) error {
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, rawHdrs, headers, err := p.s.resolveSessionSource(sctx, ss, c, &src)
	if err != nil {
		return err
	}
	grantSrc := src
	grantSrc.URL = raw
	grantSrc.Headers = rawHdrs
	renew := src.streamOpenURL != "" && !probe
	previous := p.s.sessionGrant(ss)
	if renew {
		if previous != nil && previous.ownedRelay.Load() {
			if h := previous.hlsIfAny(); h != nil {
				if h.renewalPositions().video.valid {
					err := p.overlapRenewal(sctx, ss, grantSrc, headers, h)
					if !errors.Is(err, ErrProviderBusy) && !errors.Is(err, errRenewalChangedInputFormat) {
						return err
					}
				}
				p.renewalPositions = p.drainForRenewal(sctx, h)
			}
		}
	}
	// End the old readers before revoking their URL. Otherwise the old
	// muxer can keep restarting against a grant we just removed.
	p.launchMu.Lock()
	p.retireForReplacement()
	p.launchMu.Unlock()
	p.s.revokeInput(ss)
	if previous.copyInputFailingOver() && previous.source != "" && previous.source == providerSourceID(c, src) {
		// Give the other renditions a chance to drop the failed grant so
		// switching feeds on a one-slot account can acquire the same slot.
		wait := time.NewTimer(time.Second)
		defer wait.Stop()
		select {
		case <-previous.copyInput.retired:
		case <-wait.C:
		case <-sctx.Done():
			return sctx.Err()
		}
	}
	ss.setSniffedManifest(nil)
	if err := p.s.grantInputForContext(sctx, ss, grantSrc, headers, true, p.s.latencyPolicy().TargetLatency()); err != nil {
		return err
	}
	started := false
	ss.mu.Lock()
	oldURL, oldSource, oldHeaders := ss.inputURL, ss.inputSource, ss.inputHeaders
	ss.inputURL, ss.inputSource, ss.inputHeaders = raw, grantSrc, headers.Clone()
	ss.mu.Unlock()
	defer func() {
		if !started {
			p.s.revokeInput(ss)
			ss.mu.Lock()
			ss.inputURL, ss.inputSource, ss.inputHeaders = oldURL, oldSource, oldHeaders
			ss.mu.Unlock()
		}
	}()
	if _, err := p.s.paceSessionInput(sctx, ss); err != nil {
		return err
	}
	// Open through the grant before starting another muxer. A fresh grant
	// re-reads the manifest or opens a new TS tap and reports real upstream
	// failures even if the codec probe can be served from cache.
	if _, _, err := p.s.sniffInput(sctx, ss, 7); err != nil {
		return err
	}
	if renew {
		if err := p.s.prepareRenewal(sctx, p.s.sessionGrant(ss), ss.sniffedManifestFor(raw), p.renewalPositions); err != nil {
			return err
		}
	}
	p.mu.Lock()
	info, dec, cut := p.info, p.dec, p.cut
	p.mu.Unlock()
	if probe {
		probed, err := p.s.probeSessionInput(sctx, ss)
		if err != nil {
			return err
		}
		if probed == nil || probed.Video() == nil {
			return &TuneError{Code: "no_video", Stage: "probe", cause: core.ErrNotAvailable}
		}
		info = *probed
		info.Duration = 0
		dec, cut, _ = p.s.relayPlan(ss, info)
	}
	err = p.start(sctx, info, dec, cut, false, !renew)
	started = err == nil
	if started {
		p.renewalPositions = relaySourcePositions{}
		ss.mu.Lock()
		ss.info.ActiveSourceID = src.ID
		ss.mu.Unlock()
	}
	return err
}

// grantDirectInput grants a Direct session's input. The tune's sniff and
// probe and any relay started later all read through this one grant, and it
// is reserve-aware from the start: a relay joins its input as deep as the
// channel's stability reserve allows (an HLS provider's trimmed backlog, or
// what a TS tap holds, such as a connect burst) without a second provider
// connection. The lead covers the first owned playlist's window, so the
// reserve is still whole once that window is out. With no reserve (Fastest)
// it is the plain live-edge grant.
func (s *Service) grantDirectInput(ss *session, src StreamSource, headers http.Header) error {
	return s.grantSteadyInputLead(ss, src, headers, s.latencyPolicy().TargetLatency())
}
