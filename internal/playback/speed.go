package playback

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Speed-coupled down-failover (#28, #385): when the bytes of a release arrive
// from Usenet slower than the media itself plays, the client will starve.
// Swap to a lower-bitrate candidate before that happens. The slow release
// is still playable, so delivery evidence only demotes it temporarily.

const speedWindow = 20 // seconds of fetch evidence considered

// speedTracker measures effective post-warmup source-read delivery, including
// cached bytes. It is NOT fresh network throughput: play-ahead is reflected
// when its bytes are consumed, and idle time between reads is excluded. Never
// teach provider capacity from this demand-driven estimate. Evidence ages out
// per second.
type speedTracker struct {
	bytes [speedWindow + 1]int64
	durNs [speedWindow + 1]int64
	secs  [speedWindow + 1]int64
	reads [speedWindow + 1]int64
	first [speedWindow + 1]time.Time
	last  [speedWindow + 1]time.Time
}

func (t *speedTracker) add(n int64, dur time.Duration, now time.Time) {
	sec := now.Unix()
	i := int(sec % int64(len(t.bytes)))
	if i < 0 {
		i = -i
	}
	if t.secs[i] != sec {
		t.secs[i], t.bytes[i], t.durNs[i] = sec, 0, 0
		t.reads[i] = 0
		t.first[i], t.last[i] = now, now
	}
	if now.Before(t.first[i]) {
		t.first[i] = now
	}
	if now.After(t.last[i]) {
		t.last[i] = now
	}
	t.reads[i]++
	t.bytes[i] += n
	t.durNs[i] += dur.Nanoseconds()
}

func (t *speedTracker) reset() { *t = speedTracker{} }

func (t *speedTracker) rate(now time.Time) (float64, bool) {
	rate := t.evidence(now, 0).bps
	return rate, rate > 0
}

type readEvidence struct {
	first, last time.Time
	bps         float64
}

// evidence requires several post-warmup reads, at least a second of read time,
// and a span measured between completed reads.
func (t *speedTracker) evidence(now time.Time, minWindow time.Duration) (e readEvidence) {
	sec := now.Unix()
	var bytes, durNs, reads int64
	for i := range t.bytes {
		if d := sec - t.secs[i]; d >= 0 && d <= speedWindow && t.reads[i] > 0 && !t.last[i].After(now) {
			reads += t.reads[i]
			bytes += t.bytes[i]
			durNs += t.durNs[i]
			if e.first.IsZero() || t.first[i].Before(e.first) {
				e.first = t.first[i]
			}
			if t.last[i].After(e.last) {
				e.last = t.last[i]
			}
		}
	}
	if reads >= 4 && bytes >= 256<<10 && durNs >= int64(time.Second) && e.last.Sub(e.first) >= minWindow {
		e.bps = float64(bytes) / (float64(durNs) / float64(time.Second))
	}
	return
}

func minObservationWindow(grace time.Duration) time.Duration {
	if grace < 6*time.Second {
		return 0
	}
	return min(6*time.Second, grace/3)
}

type deliverySample struct {
	at      time.Time
	bytes   int64
	fetches int64
	busy    time.Duration
}

// deliveryTracker measures wall-clock network delivery from core.SourceDelivery
// snapshots (including near read-ahead and disk play-ahead) over a bounded
// post-warmup window. Never feed resolver capacity hints from steady-state
// consumer-paced wall-clock windows; use burstRate only while unthrottled.
type deliveryTracker struct {
	samples      [12]deliverySample
	count        int
	lastBytes    int64
	lastProgress time.Time
}

func (d *deliveryTracker) reset() { *d = deliveryTracker{} }

func (d *deliveryTracker) record(cur core.SourceDelivery, now time.Time) {
	if cur.Bytes != d.lastBytes {
		d.lastBytes, d.lastProgress = cur.Bytes, now
	}
	keep := 0
	for i := 0; i < d.count; i++ {
		s := d.samples[i]
		if !now.Before(s.at) && now.Sub(s.at) <= speedWindow*time.Second && cur.Bytes >= s.bytes && cur.Fetches >= s.fetches && (cur.Busy == 0 || cur.Busy >= s.busy) {
			d.samples[keep] = s
			keep++
		}
	}
	d.count = keep
	if d.count == 0 {
		d.samples[0] = deliverySample{at: now, bytes: cur.Bytes, fetches: cur.Fetches, busy: cur.Busy}
		d.count = 1
		return
	}
	last := d.samples[d.count-1]
	if now.Sub(last.at) >= time.Second {
		if d.count == len(d.samples) {
			copy(d.samples[:], d.samples[1:])
			d.count--
		}
		d.samples[d.count] = deliverySample{at: now, bytes: cur.Bytes, fetches: cur.Fetches, busy: cur.Busy}
		d.count++
	}
}

// rates returns wall-clock delivery and active fetch throughput. Callers
// must gate the latter on demand before reporting it as provider capacity.
func (d *deliveryTracker) rates(cur core.SourceDelivery, now time.Time, minSpan time.Duration) (wall, burst float64) {
	d.record(cur, now)
	base := d.samples[0]
	span := now.Sub(base.at)
	bytes := cur.Bytes - base.bytes
	if span < minSpan || cur.Fetches-base.fetches < 4 || bytes < 256<<10 {
		return 0, 0
	}
	wall = float64(bytes) / span.Seconds()
	if cur.Busy > 0 {
		if busy := cur.Busy - base.busy; busy >= time.Second {
			burst = float64(bytes) / busy.Seconds()
		}
	} else if cur.InFlight > 0 {
		burst = wall
	}
	return
}

type playbackSpeedEvidence struct {
	epoch       uint64
	read        readEvidence
	blocked     time.Duration
	pending     *sourceRead
	hasDelivery bool
	delivery    core.SourceDelivery
	netBps      float64
	netProgress time.Time
	burstBps    float64
	clientBps   float64
}

func (m *Manager) speedEvidence(s *session, g *generation, now time.Time) (e playbackSpeedEvidence, valid bool) {
	e.pending = g.reads.oldest(now)
	if e.pending != nil {
		e.blocked = now.Sub(e.pending.start)
	}
	if rep, ok := g.src.(core.SourceDeliveryReporter); ok {
		e.delivery, e.hasDelivery = rep.SourceDelivery(), true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != g || s.closed || s.viewerState == "paused" || s.viewerState == "stopped" {
		return e, false
	}
	s.speedMu.Lock()
	defer s.speedMu.Unlock()
	e.epoch = s.speedEpoch
	minWin := minObservationWindow(m.opts.SpeedGrace)
	e.read = s.speed.evidence(now, minWin)
	e.clientBps = s.clientWrites.evidence(now, minWin).bps
	if e.hasDelivery {
		minNetSpan := max(minWin, min(4*time.Second, max(time.Second, m.opts.SpeedGrace)))
		e.netBps, e.burstBps = s.delivery.rates(e.delivery, now, minNetSpan)
		e.netProgress = s.delivery.lastProgress
	}
	return e, true
}

const downFailoverHeadroom = 0.7
const deadSourceReadTime = 8 * time.Second

// ownFile reports a file from the owner's folders.
func (g *generation) ownFile() bool { return strings.HasPrefix(g.releaseID(), "local:") }

// waitsSilently reports a source whose reads can hang without an error.
func (g *generation) waitsSilently() bool {
	return g.ownFile() || g.res != nil && g.res.Release.Protocol == core.ProtocolUsenet
}

func (e playbackSpeedEvidence) sourceRate() float64 {
	if e.hasDelivery {
		if e.burstBps > 0 {
			return e.burstBps
		}
		// Cache hits and a viewer's idle gaps cannot establish source capacity.
		return 0
	}
	return e.read.bps
}

func (e playbackSpeedEvidence) stallBps(media float64) float64 {
	rate := e.read.bps
	if e.hasDelivery {
		rate = e.netBps
	}
	if rate < media {
		return rate
	}
	return 0
}

// mediaBps is the playback rate of a generation in bytes per second.
func mediaBps(info core.MediaInfo, size int64) float64 {
	if info.BitrateKbps > 0 {
		return float64(info.BitrateKbps) * 1000 / 8
	}
	if size > 0 && info.Duration > 0 {
		return float64(size) / info.Duration.Seconds()
	}
	return 0
}

// RecentSourceRouteKbps reports raw measured input capacity for runtime rendition warming.
func (m *Manager) RecentSourceRouteKbps(ps *core.PlaySession) int {
	if remoteSourceBitrate(ps) == 0 {
		return 0
	}
	if measured, ok := m.deps.Resolver.(interface{ RecentPlaybackSourceRate(core.Release) float64 }); ok {
		return int(measured.RecentPlaybackSourceRate(ps.Resolution.Release) * 8 / 1000)
	}
	return 0
}

// SourceRateBudget returns an output budget when recent measured source
// delivery is below the selected file's bitrate.
func (m *Manager) SourceRateBudget(ps *core.PlaySession) (sourceKbps, outputKbps int) {
	need := remoteSourceBitrate(ps)
	measured, ok := m.deps.Resolver.(interface{ RecentPlaybackSourceRate(core.Release) float64 })
	if need == 0 || !ok {
		return 0, 0
	}
	rate := measured.RecentPlaybackSourceRate(ps.Resolution.Release)
	if rate <= 0 || rate >= need {
		return 0, 0
	}
	// Leave room for segmented output peaks.
	return int(need * 8 / 1000), int(rate * 8 * .75 / 1000)
}

// ColdCopyRateBudget bounds delivery for a remote UHD remux when no useful
// rate has been measured. Encoding still reads the original source.
func (m *Manager) ColdCopyRateBudget(ps *core.PlaySession) (sourceKbps, outputKbps int) {
	need := remoteSourceBitrate(ps)
	if need == 0 {
		return 0, 0
	}
	if measured, ok := m.deps.Resolver.(interface{ RecentPlaybackSourceRate(core.Release) float64 }); ok &&
		measured.RecentPlaybackSourceRate(ps.Resolution.Release) > 0 {
		return 0, 0
	}
	const highRateUHDKbps = 80_000
	const coldOutputCapKbps = 30_000
	sourceKbps = int(need * 8 / 1000)
	video := ps.Info.Video()
	if (video.Width >= 3800 || video.Height >= 2000) && sourceKbps >= highRateUHDKbps {
		return sourceKbps, coldOutputCapKbps
	}
	return 0, 0
}

func remoteSourceBitrate(ps *core.PlaySession) float64 {
	if ps == nil || ps.Resolution == nil || ps.Info.Video() == nil || ps.Info.Estimated {
		return 0
	}
	protocol := ps.Resolution.Release.Protocol
	if protocol != core.ProtocolUsenet && protocol != core.ProtocolTorrent && protocol != core.ProtocolHTTP {
		return 0
	}
	need := mediaBps(ps.Info, ps.Info.Size)
	// Container metadata can report a stream bitrate instead of the
	// file's rate. A copy still needs to read the entire file.
	if ps.Info.Duration > 0 {
		need = max(need, float64(ps.Info.Size)/ps.Info.Duration.Seconds())
	}
	return need
}

// noteFetch records post-warmup source reads. Dropping fast reads biases
// delivery downward by discarding the bytes that read-ahead supplied.
func (s *session) noteFetch(n int, elapsed time.Duration, now time.Time) {
	if n <= 0 || elapsed <= 0 {
		return
	}
	s.speedMu.Lock()
	s.speed.add(int64(n), elapsed, now)
	s.speedMu.Unlock()
}

func (s *session) recordDelivery(cur core.SourceDelivery, now time.Time) {
	s.speedMu.Lock()
	s.delivery.record(cur, now)
	s.speedMu.Unlock()
}

// noteReadPos tracks the read position for seek detection and for the
// timestamp a down-failover resumes at. It returns warmup=true for the cold
// first read of a generation or seek, and restarts the grace period on jumps.
func (s *session) noteReadPos(off int64, n int, now time.Time, grace time.Duration) (warmup bool) {
	s.speedMu.Lock()
	defer s.speedMu.Unlock()
	if s.expectPos < 0 {
		warmup = true
	} else if off != s.expectPos {
		warmup = true
		s.graceUntil = now.Add(grace)
		s.gracePeakBuffer = 0
		s.resetSpeedEvidenceLocked()
	}
	// A tail/index probe or a previous forward seek is not the playhead.
	// Following it with an earlier media read must move this position back.
	s.lastSrcPos = off + int64(n)
	s.expectPos = off + int64(n)
	return warmup
}

// noteSpeedSeek drops measurements from the abandoned output playhead,
// including buffered seeks that need no new byte range.
func (s *session) noteSpeedSeek(at time.Time, grace time.Duration) {
	s.speedMu.Lock()
	defer s.speedMu.Unlock()
	if !at.After(s.speedSeekAt) {
		return
	}
	s.speedSeekAt = at
	if until := at.Add(grace); until.After(s.graceUntil) {
		s.graceUntil = until
	}
	s.gracePeakBuffer = 0
	s.resetSpeedEvidenceLocked()
}

// resetSpeed restarts speed evidence for a new generation.
func (s *session) resetSpeed(now time.Time, grace time.Duration) {
	s.speedMu.Lock()
	s.resetSpeedEvidenceLocked()
	s.genSince = now
	s.graceUntil = now.Add(grace)
	s.gracePeakBuffer = 0
	s.lastSrcPos = 0
	s.expectPos = -1
	s.speedMu.Unlock()
}

func (s *session) resetSpeedEvidenceLocked() {
	s.speedEpoch++
	s.speed.reset()
	s.clientWrites.reset()
	s.delivery.reset()
	s.clearSlowChecksLocked()
}

func (s *session) clearSlowChecksLocked() {
	s.slowSpeedChecks = slowSpeedChecks{}
	s.deliverySlowChecks = slowSpeedChecks{}
}

type slowSpeedChecks struct {
	slowChecks       int
	lastSlowRead     time.Time
	slowBlockedSince time.Time
}

func advanceSlowSpeedChecks(checks *slowSpeedChecks, eligible bool, ratio float64, blocked time.Duration, now time.Time, read readEvidence, clearlySourceLimited bool) (fresh bool, count int) {
	switch {
	case !eligible || ratio >= 1:
		*checks = slowSpeedChecks{}
	case blocked >= 6*time.Second:
		since := now.Add(-blocked)
		if !since.Equal(checks.slowBlockedSince) {
			*checks = slowSpeedChecks{slowBlockedSince: since}
		}
		fresh = true
	default:
		if !checks.slowBlockedSince.IsZero() || read.first.After(checks.lastSlowRead) {
			*checks = slowSpeedChecks{}
		}
		sampledAt := read.last
		if clearlySourceLimited {
			sampledAt = now
		}
		if sampledAt.After(checks.lastSlowRead) {
			checks.lastSlowRead = sampledAt
			fresh = true
		}
	}
	if fresh {
		checks.slowChecks++
	}
	return fresh, checks.slowChecks
}

func encoderBound(s *session, hls core.HLSSession) bool {
	if s != nil {
		if g := s.current(); g != nil && g.videoAbsent() {
			return false
		}
	}
	src, ok := hls.(encoderStatusSource)
	if !ok {
		return false
	}
	st := src.EncoderStatus()
	return st != nil && !st.Decision.VideoCopy && st.Phase == "running" && st.Speed > 0 && st.Speed < 0.95
}

// observeTimelineStall corroborates Vela client throughput with a mid-play
// stall. For source delivery it also requires a slow source read rate and
// checks that the server buffer lacks a healthy reserve.
func (m *Manager) observeTimelineStall(s *session, now time.Time, sampled *generation, evidence playbackSpeedEvidence) {
	if s == nil || s.caps.BroadcastBitrateKbps > 0 {
		return
	}
	s.mu.Lock()
	stalls := s.exp.stallCount(now)
	newStall := !s.caps.NoPlaybackTelemetry && stalls > s.stallObserved
	if newStall {
		s.stallObserved = stalls
	}
	viewerState, position := s.viewerState, s.viewerPosition
	g := s.cur
	closed := s.closed
	s.mu.Unlock()
	if !newStall || g == nil || closed || viewerState == "paused" || viewerState == "stopped" {
		return
	}
	if hls, hasHLS := m.deps.HLSLookup(s.id); hasHLS && hls != nil {
		if pull, ok := hls.(core.ClientPullSource); ok {
			if delivery := pull.ClientPull(position); delivery.ViewerLimited() {
				m.observeClientLinkStall(s, g, hls, delivery, now)
				return
			}
		}
		if encoderBound(s, hls) {
			return
		}
	}
	s.mu.Lock()
	if s.cur == g {
		s.clientLinkStalls = 0
		copy(g.stallTimes[:], g.stallTimes[1:])
		g.stallTimes[len(g.stallTimes)-1] = now
	}
	s.mu.Unlock()
	if s.caps.Protocol == "vela" {
		if observer, ok := m.deps.Resolver.(core.ClientDeliveryEstimator); ok {
			observer.ObserveClientStall(s.ident.userID, s.caps)
		}
	}
	observer, yes := m.deps.Resolver.(core.SourceDeliveryObserver)
	if !yes {
		return
	}
	if _, buffer, bufferKnown := m.repairHorizon(g, core.RepairEvent{Offset: -1}); bufferKnown && buffer >= 12*time.Second {
		return
	}
	media := mediaBps(g.infoSnapshot(), g.src.Size())
	if media <= 0 {
		return
	}
	if g != sampled {
		var valid bool
		evidence, valid = m.speedEvidence(s, g, now)
		if !valid {
			return
		}
	}
	if stallBps := evidence.stallBps(media); stallBps > 0 {
		observer.ObserveSourceStall(g.res.Release, stallBps)
	}
}

// speedLoop periodically evaluates every session's fetch rate.
func (m *Manager) speedLoop() {
	t := time.NewTicker(m.opts.SpeedCheckInterval)
	defer t.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-t.C:
			m.checkSpeeds()
		}
	}
}

// checkSpeeds runs one down-failover evaluation over all live sessions.
func (m *Manager) checkSpeeds() {
	now := m.now()
	m.mu.Lock()
	list := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		list = append(list, s)
	}
	m.mu.Unlock()
	for _, s := range list {
		m.checkSpeed(s, now)
	}
}

func (m *Manager) checkSpeed(s *session, now time.Time) {
	// Continuous channel decoders have no per-session HLS swap target. Their
	// clock handles stalled sources and preserves the actual scheduled offset.
	if s.caps.BroadcastBitrateKbps > 0 {
		return
	}
	g := s.current()
	if g == nil || s.isClosed() {
		return
	}
	s.mu.Lock()
	decision, downs, misses, viewerState := s.decision, s.downFailovers, s.downMisses, s.viewerState
	startupEpoch, tracksStartup := s.startupDeliveryEpoch, s.tracksStartupDeliveryLocked(g)
	realPlay := !s.caps.Download && (viewerState == "playing" || !s.exp.pictureAt.IsZero() ||
		s.caps.NoPlaybackTelemetry && s.mediaDeliveredLocked())
	s.mu.Unlock()
	if viewerState == "paused" || viewerState == "stopped" {
		s.mu.Lock()
		s.encoderRecoveryReason, s.encoderRunway = "", nil
		s.mu.Unlock()
		s.speedMu.Lock()
		s.encoderSlowChecks = 0
		s.clearSlowChecksLocked()
		s.speedMu.Unlock()
		return
	}
	hls, hasHLS := m.deps.HLSLookup(s.id)
	hasHLS = hasHLS && hls != nil
	var recovery core.RecoveryBuffer
	seekSource, tracksSeeks := hls.(core.RecoveryBufferSource)
	if tracksSeeks {
		recovery = seekSource.RecoveryBuffer()
		s.noteSpeedSeek(recovery.SeekAt, m.opts.SpeedGrace)
	}
	evidence, valid := m.speedEvidence(s, g, now)
	if !valid {
		return
	}
	media := mediaBps(g.infoSnapshot(), g.src.Size())
	if media > 0 && g.res != nil {
		protocol, release := g.res.Release.Protocol, g.releaseID()
		rate, measuredAt := evidence.sourceRate(), evidence.read.last
		if evidence.hasDelivery {
			measuredAt = now
		}
		if protocol == core.ProtocolUsenet {
			release = ""
		}
		if !hasHLS && decision == core.DecisionDirectPlay && (protocol == core.ProtocolTorrent || protocol == core.ProtocolHTTP) {
			if source, ok := g.src.(interface{ DirectPlaybackCapacity() float64 }); ok {
				if capacity := source.DirectPlaybackCapacity(); capacity > 0 && capacity < media && (rate <= 0 || capacity < rate) {
					rate, measuredAt = capacity, now
				}
			}
		}
		if rate > 0 {
			m.observeThroughput(s.ident.key, protocol, release, measuredAt, rate, media)
		}
	}
	blocked := evidence.blocked
	if (tracksSeeks || (!hasHLS && decision == core.DecisionDirectPlay)) &&
		m.checkStartupStarvation(s, g, recovery, blocked, now, startupEpoch) {
		return
	}
	m.noteTimelineStall(s, now)
	m.observeTimelineStall(s, now, g, evidence)
	// A blocked read with no recent progress needs source recovery even
	// while the player is consuming previously buffered media.
	// An own file waits like that on a drive or mount that hangs. A copy of the
	// same size elsewhere can take over once it has delivered. A slow line to
	// the viewer leaves no read waiting, so it never gets here.
	if g.waitsSilently() && blocked >= deadSourceReadTime &&
		!evidence.netProgress.After(now.Add(-deadSourceReadTime)) &&
		!evidence.read.last.After(now.Add(-deadSourceReadTime)) {
		m.recoverStalledRead(s, g, hls, seekSource, recovery, evidence.pending, now, realPlay)
		return
	}
	// Timeline stalls are independent evidence. Pulled segments can have a
	// fast cache-hit read rate and still arrive too late to play.
	s.mu.Lock()
	firstStall := g.stallTimes[0]
	lastStall := g.stallTimes[len(g.stallTimes)-1]
	replacementAllowed := s.replaceableLocked(true)
	repeated := s.cur == g && downs < m.opts.MaxDownFailovers &&
		s.stallDownAttempts < m.opts.MaxDownFailovers &&
		!firstStall.IsZero() && now.Sub(firstStall) <= 2*time.Minute &&
		(recovery.SeekAt.IsZero() || firstStall.After(recovery.SeekAt))
	viewerPosition := s.viewerPosition
	s.mu.Unlock()
	if pull, ok := hls.(core.ClientPullSource); ok && pull.ClientPull(viewerPosition).ViewerLimited() {
		s.speedMu.Lock()
		s.clearSlowChecksLocked()
		s.speedMu.Unlock()
		return
	}
	if hasHLS && m.checkEncoderSpeed(s, g, hls, time.Now()) {
		return // encoder-bound output is not evidence against the provider
	}
	retry, canRetry := g.src.(core.DirectPlayRetrier)
	retryableDirect := !hasHLS && decision == core.DecisionDirectPlay && canRetry && retry.RetryDirectPlay()
	sourceRate := evidence.sourceRate()
	linkLimit := directLinkLimit(media, sourceRate, evidence.clientBps)
	if repeated && ((hasHLS && replacementAllowed) ||
		(!hasHLS && decision == core.DecisionDirectPlay && s.canRestartDirectPlay() && ((replacementAllowed && !retryableDirect) || linkLimit > 0))) {
		if linkLimit == 0 && realPlay && media > 0 && evidence.stallBps(media) > 0 && (sourceRate <= 0 || sourceRate < media) {
			if observer, ok := m.deps.Resolver.(core.PlaybackSourceSpeedObserver); ok {
				g.observePlaybackSpeed(observer, s.ident.key, now, true)
			}
		}
		stillNeeded := func() bool {
			s.mu.Lock()
			active := !s.closed && s.viewerState != "paused" && s.viewerState != "stopped"
			s.mu.Unlock()
			return active && (!tracksSeeks || seekSource.RecoveryBuffer().SeekAt == recovery.SeekAt)
		}
		m.startDownFailover(s, g, viewerPosition, failoverOpts{
			reason: "repeated playback stalls", down: true, repeatedStalls: true,
			sourceBps: sourceRate, sourceMeasured: sourceRate > 0,
			clientLimitKbps: linkLimit,
			followPlayer:    true, preserveBuffer: true, strictDirect: !hasHLS, stillNeeded: stillNeeded,
		})
		return
	}
	// The retrier handles slow source delivery without changing the file.
	// A measured client bottleneck can still lower output on the same source.
	// A fixed file URL cannot follow a remux switch. Continue sampling
	// playback delivery even when the client cannot use a replacement.
	canAdapt := !retryableDirect && downs+misses < m.opts.MaxDownFailovers &&
		(hasHLS || s.canRestartDirectPlay())
	// HLS/DASH can swap inputs at the mapped media position. Direct play
	// can recover through a new playback decision on restartable clients.
	if !hasHLS && decision != core.DecisionDirectPlay {
		return
	}
	if media <= 0 {
		return
	}

	_, buffer, bufferKnown := m.recoveryHorizon(g, core.RepairEvent{Offset: -1}, recovery)
	recentStall := !lastStall.IsZero() && now.Sub(lastStall) <= speedWindow*time.Second &&
		(recovery.SeekAt.IsZero() || lastStall.After(recovery.SeekAt)) &&
		(!bufferKnown || buffer < 12*time.Second)
	srcDelivery, hasDelivery := evidence.delivery, evidence.hasDelivery
	readBps, netBps := evidence.read.bps, evidence.netBps
	readOK, netOK := readBps > 0, netBps > 0
	s.speedMu.Lock()
	if s.speedEpoch != evidence.epoch {
		s.speedMu.Unlock()
		return
	}
	fetch, ok := readBps, readOK
	if blocked < 6*time.Second && netOK && (!ok || netBps > fetch) && (ok || netBps >= media) {
		fetch, ok = netBps, true
	}
	age := now.Sub(s.genSince)
	grace := now.Before(s.graceUntil) || age < m.opts.SpeedGrace
	// A source that stopped delivering bytes cannot produce completed-read
	// samples. A live blocked read is evidence; a quiet/paused encoder is not.
	if evidence.hasDelivery && sourceRate > 0 && (blocked >= time.Second || recentStall || (bufferKnown && buffer < 12*time.Second)) {
		fetch, ok = sourceRate, true
	}
	sourceBps, sourceMeasured := sourceRate, sourceRate > 0
	if blocked >= 6*time.Second {
		fetch, ok = 0, true
	}
	if grace && bufferKnown && buffer > s.gracePeakBuffer {
		s.gracePeakBuffer = buffer
	}
	if !grace {
		s.gracePeakBuffer = 0
	}
	// Honour SpeedGrace on start and seek (where buffer starts near zero),
	// rescuing inside grace only when a previously built cushion (>= 12s) has
	// genuinely drained almost dry after sustained observation.
	drainingBuiltBuffer := hasHLS && bufferKnown && s.gracePeakBuffer >= 12*time.Second && buffer <= 4*time.Second && age >= 6*time.Second
	emptyBuffer := tracksSeeks && buffer == 0
	var sampleBps float64
	var sampleOK bool
	if hasDelivery {
		saturating := srcDelivery.InFlight >= 2 || (srcDelivery.Parallel <= 1 && srcDelivery.InFlight >= 1) || blocked >= time.Second
		filling := (grace && (!bufferKnown || s.gracePeakBuffer < 12*time.Second)) || (bufferKnown && buffer < 12*time.Second)
		supplyLimited := netOK && netBps < media && (!bufferKnown || buffer < 12*time.Second)
		if saturating && (filling || supplyLimited) {
			sampleBps, sampleOK = evidence.burstBps, evidence.burstBps > 0
		}
	}
	ratio := fetch / media
	clearlySourceLimited := evidence.hasDelivery && sourceRate > 0 && sourceRate < media*m.opts.SpeedThreshold &&
		age >= 6*time.Second && (blocked >= time.Second || (tracksSeeks && buffer <= 4*time.Second))
	eligible := ok && (!grace || clearlySourceLimited || (drainingBuiltBuffer && bufferRunway(buffer, ratio) <= 5*time.Second))
	// A slow verdict (and delivery-backed speed checks) requires
	// evidence that playback was actually waiting on the source: stalls, an
	// unanswered read, or a draining buffer while reads are outstanding.
	bufferDraining := (emptyBuffer || drainingBuiltBuffer || (bufferKnown && buffer < 12*time.Second)) && ratio < 1
	readsOutstanding := evidence.pending != nil || (hasDelivery && srcDelivery.InFlight > 0)
	waitingOnSource := recentStall || blocked >= time.Second || (bufferDraining && readsOutstanding)
	var freshSlow bool
	var slow int
	if canAdapt {
		freshSlow, slow = advanceSlowSpeedChecks(&s.slowSpeedChecks, eligible && (!hasDelivery || waitingOnSource), ratio, blocked, now, evidence.read, clearlySourceLimited)
	} else {
		s.slowSpeedChecks = slowSpeedChecks{}
	}
	verdictFresh, verdictSlow := advanceSlowSpeedChecks(&s.deliverySlowChecks, eligible && waitingOnSource, ratio, blocked, now, evidence.read, clearlySourceLimited)
	lastSrcPos := s.lastSrcPos
	s.speedMu.Unlock()
	if sampleOK {
		if observer, yes := m.deps.Resolver.(core.SourceDeliveryObserver); yes {
			observer.ObserveSourceDelivery(g.res.Release, sampleBps)
		}
	}
	observer, learnsPlaybackSpeed := m.deps.Resolver.(core.PlaybackSourceSpeedObserver)
	// Fresh network bytes delivered faster than playback also prove
	// recovery when the buffer is already healthy.
	fastSource := sourceRate >= media*1.15 && (!hasDelivery || sampleOK || evidence.burstBps >= media*1.15 || netBps >= media*1.15)
	if learnsPlaybackSpeed && realPlay && !grace && blocked < time.Second && fastSource {
		g.observePlaybackSpeed(observer, s.ident.key, now, false)
	}
	// A replacement can look slow while building its first buffer. Only
	// prepare another release once the current one shows sustained trouble.
	replacementAtRisk := eligible && slow >= 2 && bufferKnown && bufferRunway(buffer, ratio) <= 5*time.Second
	prepareAlternate := !g.historyFailover || replacementAtRisk
	if canAdapt && prepareAlternate && hasHLS && ok && ratio < 1 {
		m.prepareSpeedAlternate(g)
	}
	if !eligible || g.historyFailover && hasHLS && !replacementAtRisk {
		return
	}
	// Begin bounded preparation before the buffer is empty. A source slightly
	// faster than average still needs headroom for bursts, but never switch it
	// solely for lacking that headroom.
	if canAdapt && prepareAlternate && hasHLS && !grace && ratio < 1.2 {
		m.prepareSpeedAlternate(g)
	}
	// A comfortable buffer is direct evidence that recovery can wait, even
	// when completed source reads look slow. Apply this to every path.
	if bufferKnown && bufferRunway(buffer, ratio) > 25*time.Second {
		return
	}
	isUrgent := func(count int) bool {
		return count >= 2 && (clearlySourceLimited || (hasHLS &&
			((!grace && ratio < 1 && (emptyBuffer || (bufferKnown && bufferRunway(buffer, ratio) <= 25*time.Second))) ||
				(grace && drainingBuiltBuffer && ratio < m.opts.SpeedThreshold && bufferRunway(buffer, ratio) <= 5*time.Second))))
	}
	triggered := func(fresh bool, count int) bool {
		return fresh && (isUrgent(count) || (!grace && ratio < m.opts.SpeedThreshold && count >= m.opts.SpeedSlowChecks))
	}
	adaptTriggered := canAdapt && triggered(freshSlow, slow)
	verdictTriggered := waitingOnSource && triggered(verdictFresh, verdictSlow)
	if !adaptTriggered && !verdictTriggered {
		return
	}
	var at time.Duration
	if position, ok := hls.(core.PlaybackPosition); ok {
		at = position.RequestedPosition()
	} else {
		at = g.timeMapSnapshot().TimeAt(lastSrcPos)
	}
	s.speedMu.Lock()
	if s.speedEpoch != evidence.epoch {
		s.speedMu.Unlock()
		return
	}
	if adaptTriggered {
		s.slowSpeedChecks.slowChecks = 0
	}
	if verdictTriggered {
		s.deliverySlowChecks.slowChecks = 0
	}
	s.speedMu.Unlock()
	if tracksStartup {
		s.noteStartupDeliveryInterruption(g, startupEpoch)
	}
	if verdictTriggered && learnsPlaybackSpeed && realPlay {
		g.observePlaybackSpeed(observer, s.ident.key, now, true)
	}
	if !adaptTriggered {
		return
	}
	if observer, yes := m.deps.Resolver.(core.SourceDeliveryObserver); yes {
		if stallBps := evidence.stallBps(media); stallBps > 0 {
			observer.ObserveSourceStall(g.res.Release, stallBps)
		}
	}
	attrs := []any{
		"session", s.id, "key", s.ident.key, "release", g.res.Release.Name,
		"fetchBps", int64(fetch), "sourceReadBps", int64(readBps), "mediaBps", int64(media), "at", at,
		"buffer", buffer, "bufferKnown", bufferKnown, "runway", bufferRunway(buffer, ratio), "blockedRead", blocked, "seekAt", recovery.SeekAt,
	}
	if hasDelivery {
		attrs = append(attrs,
			"networkFetchBps", int64(netBps),
			"parallel", srcDelivery.Parallel,
			"inFlight", srcDelivery.InFlight,
			"pipelineDepth", srcDelivery.PipelineDepth,
		)
	}
	m.log.Warn("source slower than playback", attrs...)
	stillNeeded := func() bool {
		s.mu.Lock()
		active := s.cur == g && !s.closed && s.viewerState != "paused" && s.viewerState != "stopped"
		s.mu.Unlock()
		s.speedMu.Lock()
		sameEpoch := s.speedEpoch == evidence.epoch
		s.speedMu.Unlock()
		if !active || !sameEpoch {
			return false
		}
		if !tracksSeeks {
			return true
		}
		b := seekSource.RecoveryBuffer()
		if b.SeekAt != recovery.SeekAt {
			return false
		}
		if !emptyBuffer {
			return true
		}
		_, remaining, _ := m.recoveryHorizon(g, core.RepairEvent{Offset: -1}, b)
		return bufferRunway(remaining, ratio) <= 25*time.Second
	}
	m.startDownFailover(s, g, at, failoverOpts{
		reason: "source slower than playback", down: true, slowSource: hasHLS, sourceBps: sourceBps, sourceMeasured: sourceMeasured,
		followPlayer: true, preserveBuffer: true, stillNeeded: stillNeeded, sourceStarved: emptyBuffer,
	})
}

// noteFailedDownFailover bounds unsuccessful adaptation attempts without
// stopping a source that is still delivering. Slow is not broken.
func (m *Manager) noteFailedDownFailover(s *session, tried []string) {
	if m.opts.MaxDownFailovers < 0 || s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	for _, id := range tried {
		if id != "" && !slices.Contains(s.downTried, id) {
			s.downTried = append(s.downTried, id)
		}
	}
	s.downMisses++
	s.mu.Unlock()
}

func (m *Manager) startDownFailover(s *session, g *generation, at time.Duration, opts failoverOpts) bool {
	if !g.backgroundFailover.CompareAndSwap(false, true) {
		return false
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		g.backgroundFailover.Store(false)
		return false
	}
	m.wg.Add(1)
	m.mu.Unlock()
	if opts.repeatedStalls {
		s.mu.Lock()
		g.stallTimes = [3]time.Time{}
		s.stallDownAttempts++
		s.mu.Unlock()
	}
	go func() {
		defer m.wg.Done()
		defer g.backgroundFailover.Store(false)
		ctx, cancel := context.WithTimeout(m.ctx, m.opts.FailoverTimeout)
		defer cancel()
		// Stopping the session ends the swap; retiring g does not.
		if s.stopCtx != nil {
			stop := context.AfterFunc(s.stopCtx, cancel)
			defer stop()
		}
		if _, err := m.failoverWith(ctx, s, g, at, opts); err != nil && ctx.Err() == nil &&
			!errors.Is(err, errRequireRemux) && !errors.Is(err, errChosenSourceTooSlow) {
			if opts.hardStall {
				m.log.Warn("stalled source recovery failed", "session", s.id, "err", err)
			} else {
				m.log.Error("down-failover failed", "session", s.id, "err", err)
			}
		}
	}()
	return true
}

// A lower output rate can help delivery, but the encoder still reads the
// original input at its original bitrate. Keep the generation and its pin.
func (m *Manager) reduceOutputBitrate(ctx context.Context, s *session, g *generation, limitKbps int, reason string) error {
	hls, ok := m.deps.HLSLookup(s.id)
	if !ok {
		return core.ErrNotAvailable
	}
	reducer, ok := hls.(core.OutputBitrateReducer)
	if !ok {
		return core.ErrNotAvailable
	}
	d, err := reducer.ReduceOutputBitrate(ctx, m.urlFor(g), limitKbps)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.downFailovers++
	s.mu.Unlock()
	d.Reason = reason
	m.SetDecision(s.id, d)
	s.resetSpeed(m.now(), m.opts.SpeedGrace)
	m.log.Warn("no release fits source budget; reducing encoded output bitrate on the current source",
		"session", s.id, "inputBps", int64(replacementBps(g, 0)), "outputBudgetKbps", limitKbps)
	return nil
}

// A socket write can block even when the source is keeping up. Compare
// source capacity and client backpressure independently.
func directLinkLimit(media, source, client float64) int {
	if media <= 0 || source < media || client <= 0 || client >= media {
		return 0
	}
	return int(client * downFailoverHeadroom * 8 / 1000)
}

// restartDirectAtBitrate uses the existing direct-play renegotiation path
// without reopening the input. The original byte-range URL is retired.
func (m *Manager) restartDirectAtBitrate(s *session, g *generation, at time.Duration, limit int, reason string) bool {
	info := g.infoSnapshot()
	if !s.canRestartDirectPlay() || m.sessionVideoOff(s) || limit <= 0 ||
		float64(limit)*1000/8 >= replacementBps(g, 0) || info.Video() == nil {
		return false
	}
	s.mu.Lock()
	if s.closed || s.cur != g || s.decision != core.DecisionDirectPlay || s.requiresRemux ||
		s.originalRevision != "" || s.isKind() {
		s.mu.Unlock()
		return false
	}
	s.requiresRemux = true
	s.directRestartAt = at
	s.directRestartBitrate = limit
	s.replacementRestartHeight = 0
	s.directRestartReason = reason
	s.directBitrateRestart.Store(true)
	s.downFailovers++
	s.mu.Unlock()
	m.recordTimeline(s, TimelineEvent{
		Kind: "failover", Level: "warn", Failing: true,
		Message: "Adapting down from " + releaseLabel(g.res.Release), Detail: reason,
	})
	m.emitEvent("downfailover", s, nil)
	s.resetSpeed(m.now(), m.opts.SpeedGrace)
	return true
}
