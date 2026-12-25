package livetv

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/streamgrant"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const (
	segmentDuration = 4 * time.Second

	liveSampleBudget = 5 * time.Second
	iptvProbeBudget  = 8 * time.Second
	iptvStartFloor   = 8 * time.Second
	iptvStartMax     = 12 * time.Second
)

// iptvSourceStartBudget gives post-probe stream startup its own bounded window
// once probing proved the input answers. Slower routes (such as an outbound
// SOCKS5 proxy) take longer per round-trip to open playlists and first
// segments too, so the window scales from the probe's measured duration rather
// than a proxy-specific constant.
func iptvSourceStartBudget(probeElapsed time.Duration) time.Duration {
	return min(max(iptvStartFloor, probeElapsed+4*time.Second), iptvStartMax)
}

type channelLimiter interface {
	BeginChannel(*core.User, core.ClientCaps, string) error
	EndChannel(string)
}

const directChannelPrefix = "direct:"

// DirectStream describes an ephemeral direct-URL live stream (such as a
// plugin library live tab item) tuned through the HLS passthrough/relay
// pipeline without registering a Live TV channel. The plugin authorizes only
// this item and its resolver. It supplies neither a registered channel ID
// nor provider credentials for alternate sources, so a tune may refresh this
// item but cannot substitute another channel or borrow its login.
type DirectStream struct {
	ID         string
	Title      string
	URL        string
	Headers    map[string]string
	AllowCheck func(context.Context, *core.User) error
	Resolve    func(context.Context) (DirectStreamResult, error)
}

type session struct {
	velaLive             *core.VelaLivePlayback // immutable observations replaced under mu
	velaEventMu          sync.Mutex
	velaReplaced         bool                         // a Go Live successor retained the public Vela ID
	observedAudioEffects core.AudioEffects            // guarded by mu
	audioShaping         *core.LiveAudioShapingReport // guarded by mu
	archiveProgress      archiveProgress
	channelPIN           channelPINGrant
	archiveInput         bool // staged relay grants have a finite upstream
	catchUp              *catchUpSession
	outputProvider       *providerChange // direct DASH or HTTP input
	broadcastPolicy      broadcastViewerPolicy
	broadcastPolicyRead  uint64
	broadcast            *broadcastLease
	noUHD                bool // this session's 4K start failed; it gets 1080p
	ephemeral            bool
	allowCheck           func(context.Context, *core.User) error
	direct               *directStreamState
	sniffedManifest      *cachedManifest
	inputURL             string // selected upstream, immutable once the tune is ready
	inputSource          StreamSource
	inputHeaders         http.Header
	firstMediaDelivered  bool
	firstDeliveredAt     time.Time
	firstMediaByte       bool
	bytesServed          int64
	tuneStartedAt        time.Time
	startDeadline        time.Time // bounded post-probe startup window for Direct playout
	lastMediaWarning     time.Time
	consumed             bool
	mediaStarted         bool
	activeReads          atomic.Int32
	pendingDeliveries    atomic.Int32
	lastDeliveryStart    atomic.Int64
	startupCancel        context.CancelFunc // immutable after publication; cancels I/O before locking
	view                 core.PlaySession   // immutable monitoring snapshot, including pending tunes
	reserved             bool
	ready                bool
	relayInfo            *core.MediaInfo
	captionPlaylist      captionPlaylistKind // fixed when the HLS entrypoint is first served
	copyFirst            bool                // effective tune policy, fixed across failover
	steadyRefused        string              // why Steady refused this tune; Direct must not escalate back into it

	clientMediaCancelled  bool      // a media request disconnected before delivery
	broadcastOpeningUntil time.Time // opening readiness check and DASH wait deadline
	delivery              broadcastTimeline
	lateQuality           bool // the app named a quality after the tune
	tuneKbps              int  // the limit the tune itself had
	lateHeight            int  // the size that quality named

	// owned is the Ether-owned client timeline of a Direct (passthrough or
	// relay) session; ServePlaylist and ServeRelaySegment read it.
	owned *ownedLease
	// sharedInput points to the shared relay's grant owner while this viewer
	// holds its lease. Input readers can resolve it while already holding mu.
	sharedInput atomic.Pointer[session]
	dash        core.DASHSession
	http        core.HTTPSession
	// httpStart is closed when an in-flight ensureHTTP StartHLS finishes.
	// Waiters re-check liveHTTP instead of starting a second encoder.
	httpStart chan struct{}
	// rejoinDone deduplicates background broadcast rejoin for a retained
	// session; rejoin runs under ss.ctx rather than a playlist request ctx.
	rejoinDone chan struct{}
	rejoinErr  error
	// mu guards the fields above and below it. It is never held across
	// Playback.Prepare/Failover, HLS SwapInput, programme lookups, probing
	// or upstream I/O: preparers work on a staged
	// snapshot (prepareMu serializes them) and publish under mu only after
	// validating generation. getSession/ServeSegment/close therefore stay
	// responsive while a tune or playlist preparation is in flight.
	mu sync.Mutex
	// generation is guarded by mu and bumped by close; a preparer that
	// snapshotted an older generation discards its staged result.
	generation int64
	// prepareMu serializes tune/playlist preparation for this session. It
	// is deliberately separate from mu so that slow preparation blocks
	// neither media serving nor close.
	prepareMu sync.Mutex
	// ctx is the session lifetime, cancelled by close; preparation I/O is
	// bound to it (bindContext) so Stop cancels a slow Prepare/probe.
	ctx    context.Context
	cancel context.CancelFunc
	// bound holds the cancels of live bindContext contexts. close cancels
	// them synchronously, so every bound context (a Playback.Failover or
	// Prepare in flight, including its internal retries) is cancelled
	// before Stop returns; context.AfterFunc alone runs in a new goroutine
	// and can lag.
	boundMu     sync.Mutex
	bound       map[uint64]context.CancelFunc
	boundSeq    uint64
	info        SessionInfo
	streamGrant string
	user        core.User
	caps        core.ClientCaps
	last        time.Time
	lastControl time.Time
	closed      bool
}

func (ss *session) setSniffedManifest(cm *cachedManifest) {
	if ss == nil {
		return
	}
	ss.mu.Lock()
	ss.sniffedManifest = cm
	direct := ss.direct
	ss.mu.Unlock()
	if direct != nil && cm != nil && cm.isMaster {
		direct.setManifest(cm)
	}
}

func (ss *session) sniffedManifestFor(raw string) *cachedManifest {
	if ss == nil || raw == "" {
		return nil
	}
	ss.mu.Lock()
	cm := ss.sniffedManifest
	direct := ss.direct
	ss.mu.Unlock()
	if direct != nil {
		if dm := direct.manifestFor(raw); dm != nil {
			return dm
		}
		// Never hand back a stale session copy if the direct stream was
		// invalidated on 403/410.
		if _, _, _, _, _, invalidated, _ := direct.current(); invalidated {
			return nil
		}
	}
	if cm != nil && cm.raw == raw {
		return cm
	}
	return nil
}

func (ss *session) cachedMasterFor(raw string) *cachedManifest {
	cm := ss.sniffedManifestFor(raw)
	if cm != nil && cm.isMaster {
		return cm
	}
	return nil
}

// bindContext derives a context cancelled when parent ends or when the
// session is closed, whichever comes first. A context bound after close
// began is returned already cancelled.
func (ss *session) bindContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	if ss.ctx == nil {
		return ctx, cancel
	}
	ss.boundMu.Lock()
	if ss.ctx.Err() != nil {
		ss.boundMu.Unlock()
		cancel()
		return ctx, cancel
	}
	if ss.bound == nil {
		ss.bound = map[uint64]context.CancelFunc{}
	}
	ss.boundSeq++
	id := ss.boundSeq
	ss.bound[id] = cancel
	ss.boundMu.Unlock()
	// Service shutdown cancels ss.ctx without close; that path may lag.
	stop := context.AfterFunc(ss.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
		ss.boundMu.Lock()
		delete(ss.bound, id)
		ss.boundMu.Unlock()
	}
}

// live reports why I/O for ctx must not start: ctx itself ended, or close
// has begun (it cancels ss.ctx before anything else, so any effect of a
// Stop — such as a failover gate it freed — is ordered after this check).
func (ss *session) live(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ss.ctx != nil && ss.ctx.Err() != nil {
		return core.ErrNotFound
	}
	return nil
}

// cancelBound cancels every bound context; ss.ctx must already be
// cancelled so bindContext cannot register another one afterwards.
func (ss *session) cancelBound() {
	ss.boundMu.Lock()
	bound := ss.bound
	ss.bound = nil
	ss.boundMu.Unlock()
	for _, cancel := range bound {
		cancel()
	}
}

// startOwnedHLS ties startup to the request and the returned encoder to the
// session. Once startup completes, request cancellation must not end playback.
func (s *Service) startOwnedHLS(request context.Context, ss *session, req core.HLSRequest) (core.HLSSession, context.CancelFunc, error) {
	base := ss.ctx
	if base == nil {
		base = s.serviceContext()
	}
	if base == nil {
		base = context.Background()
	}
	lifetime, cancel := context.WithCancel(base)
	stop := context.AfterFunc(request, cancel)
	hls, err := s.transcoder().StartHLS(lifetime, req)
	stop()
	if errors.Is(err, context.Canceled) && request.Err() != nil {
		err = request.Err()
	}
	if err == nil && request.Err() != nil {
		err = request.Err()
	}
	if err == nil && lifetime.Err() != nil {
		err = lifetime.Err()
	}
	if err != nil {
		cancel()
		if hls != nil {
			hls.Close()
		}
		return nil, nil, err
	}
	return hls, cancel, nil
}

func (s *Service) clockNow() time.Time {
	if s != nil && s.o.Now != nil {
		return s.o.Now()
	}
	return time.Now()
}

func (s *Service) observeSession(p *core.PlaySession, ended bool, problem string) {
	if s == nil || s.o.ObserveSession == nil || p == nil || p.ID == "" {
		return
	}
	s.o.ObserveSession(p, ended, problem)
}

func (s *Service) observePreviewCancellation(p *core.PlaySession) {
	p.AttemptOutcome = core.AttemptOutcome{State: core.AttemptCanceled, Stage: "tune", Code: core.LivePreviewCanceled}
	s.logger().Info("live preview cancelled before media", "session", p.ID, "client", p.ClientID)
	s.observeSession(p, true, "")
}

func (s *Service) sessionSnapshotLocked(ss *session, now time.Time) core.PlaySession {
	return s.sessionSnapshotLockedWithUsage(ss, now, nil)
}

func (s *Service) sessionSnapshotLockedWithUsage(ss *session, now time.Time, usage map[providerLoginKey]int) core.PlaySession {
	p := ss.view
	p.VelaLive = ss.velaLive
	if programme := ss.info.Programme; programme != nil {
		p.TitleName = programme.Item.Title
		if d := programme.End.Sub(programme.Start); d > 0 {
			p.Info.Duration = d
		}
	}
	if archive := ss.catchUp; archive != nil {
		applyPlayoutDecision(&p, archive.info.Decision)
		p.Archive = archiveIdentity(archive.info)
		p.Info.Duration = archive.info.End.Sub(archive.info.Start)
		p.Watched, p.PlayedTo = ss.archiveProgress.watched, ss.archiveProgress.reached
	} else if ss.broadcast != nil {
		p.AudioEffects |= ss.broadcast.audioEffects
	} else if ss.dash == nil && ss.owned != nil && ss.owned.relay != nil {
		relay := ss.owned.relay
		relay.mu.Lock()
		decision := relay.dec
		relay.mu.Unlock()
		applyPlayoutDecision(&p, decision)
	}
	if ss.audioShaping != nil {
		p.ObservedAudioEffects = ss.observedAudioEffects
		p.AudioShaping = &ss.audioShaping.State
		p.AudioEffects |= p.AudioShaping.Effects()
	}
	if p.LiveChannel != nil {
		ch := *p.LiveChannel
		ch.Provider, ch.PreviousProvider = ss.servingProviderLocked().snapshot(usage)
		p.LiveChannel = &ch
	}
	if ss.http != nil {
		p.DeliveryEncoderIDs = append(p.DeliveryEncoderIDs, ss.http.ID())
	}
	if ss.dash != nil {
		p.DeliveryEncoderIDs = append(p.DeliveryEncoderIDs, ss.dash.ID())
	}
	if ss.catchUp != nil && ss.catchUp.hls != nil {
		p.DeliveryEncoderIDs = append(p.DeliveryEncoderIDs, ss.catchUp.hls.ID())
	}
	liveness := s.sessionLivenessLocked(ss, now)
	p.Liveness = liveness.State
	if !ss.closed && ss.reserved && (p.Liveness == core.SessionLivenessIdle || liveness.Expired) {
		// The viewer still owns its output reservation until the reaper
		// closes it, including while the client is between requests.
		p.Liveness = core.SessionLivenessOpen
	}
	p.LastActive = ss.last
	p.BytesServed = ss.bytesServed
	if ss.firstMediaDelivered {
		p.ViewerState = "playing"
		startedAt := ss.info.StartedAt
		deliveredAt := ss.firstDeliveredAt
		if deliveredAt.IsZero() {
			deliveredAt = now
		}
		var startTime time.Duration
		if !startedAt.IsZero() && !deliveredAt.IsZero() {
			startTime = max(0, deliveredAt.Sub(startedAt))
		}
		p.Experience = &core.PlayExperience{
			Requested:   true,
			RequestedAt: startedAt,
			Pictured:    true,
			PicturedAt:  deliveredAt,
			StartTime:   startTime,
		}
	}
	return p
}

func applyPlayoutDecision(p *core.PlaySession, decision core.Decision) {
	if decision.Kind != "" {
		p.Decision = decision.Kind
		p.DecisionVideoCopy = decision.VideoCopy
		p.DecisionAudioCopy = decision.AudioCopy
		p.AudioEffects = decision.AppliedAudioEffects()
	}
}

func (ss *session) close(s *Service)        { ss.closeWithReason(s, false, false) }
func (ss *session) closeExpired(s *Service) { ss.closeWithReason(s, true, false) }

func (ss *session) cancelWork() {
	if ss.startupCancel != nil {
		ss.startupCancel()
	}
	if ss.cancel != nil {
		ss.cancel()
		ss.cancelBound()
	}
}

func (ss *session) closeWithReason(s *Service, expired, clientStopped bool) {
	ss.cancelWork()
	ss.mu.Lock()
	if ss.closed {
		ss.mu.Unlock()
		return
	}
	ss.closed = true
	ss.releaseClosedLocked(s, expired, clientStopped)
}

// releaseClosedLocked releases a claimed session and drops ss.mu before I/O.
func (ss *session) releaseClosedLocked(s *Service, expired, clientStopped bool) {
	defer s.onChannelSessionClosed(ss.info.Channel.ID)
	defer s.endPersonal(ss.info.Channel, ss.info.UserID)
	ss.generation++
	broadcast := ss.broadcast
	owned := ss.owned
	dash := ss.dash
	archive := ss.catchUp
	httpStream := ss.http
	reserved := ss.reserved
	ready, requested, delivered := ss.ready, ss.consumed, ss.firstMediaDelivered
	clientCancelled := clientStopped || ss.clientMediaCancelled
	bytesServed := ss.bytesServed
	stopInfo := ss.info
	stopSrc := ss.inputSource
	now := s.clockNow()
	end := now
	if expired && !ss.last.IsZero() && ss.last.Before(end) {
		end = ss.last
	}
	snap := s.sessionSnapshotLocked(ss, end)
	ss.publishOwnedLocked(nil)
	ss.broadcast = nil
	ss.dash = nil
	ss.http = nil
	mode := sessionPlayoutModeLocked(ss)
	ss.catchUp = nil
	snap.LastActive = end
	ss.mu.Unlock()
	if snap.VelaLive != nil && snap.VelaLive.SessionID != "" {
		s.emitDirectVelaPlayback(context.Background(), ss, "SessionStopped", nil)
	}
	if broadcast != nil {
		broadcast.close()
	}
	ss.delivery.close()
	s.revokeInput(ss)
	archive.close(s)
	owned.close()
	if dash != nil {
		dash.Close()
	}
	if httpStream != nil {
		httpStream.Close()
	}
	if reserved {
		if limiter, ok := s.o.Playback.(channelLimiter); ok {
			limiter.EndChannel(ss.info.ID)
		}
	}
	age := now.Sub(stopInfo.StartedAt)
	if ready {
		s.emitChannelStopped(stopInfo, stopSrc, age.Milliseconds(), bytesServed, mode)
	}
	var relayFailure *TuneError
	if owned != nil {
		relayFailure = owned.tl.relayFailure()
	}
	if ready && relayFailure != nil {
		s.sessionLog(ss).Warn("live relay recovery timed out", relayFailure.LogAttrs()...)
		s.observeSession(&snap, true, relayFailure.Error())
	} else if ready && !delivered && archive == nil && clientCancelled {
		s.observePreviewCancellation(&snap)
	} else if delivered {
		s.observeSession(&snap, true, "")
	} else if ready && archive != nil && !snap.Client.NoPlaybackTelemetry {
		snap.Experience = &core.PlayExperience{
			Requested: true, RequestedAt: snap.StartedAt, StartFailure: core.AppStoppedWaiting,
		}
		s.observeSession(&snap, true, "")
	}
	s.sessionLog(ss).Info("live session resources released", "ready", ready, "media_requested", requested, "media_delivered", delivered, "age", age, "viewer_reservation_released", reserved)
}

func (s *Service) Tune(ctx context.Context, u *core.User, channelID string, caps core.ClientCaps) (SessionInfo, error) {
	return s.TuneWithSession(ctx, u, channelID, caps, caps.ClientID)
}

// TuneWithSession preserves the client's playback-session identity independently
// of the server's stream, subscription and activity identities.
func (s *Service) TuneWithSession(ctx context.Context, u *core.User, channelID string, caps core.ClientCaps, clientSessionID string) (SessionInfo, error) {
	ctx, done, admissionErr := s.admitWork(ctx)
	if admissionErr != nil {
		return SessionInfo{}, admissionErr
	}
	defer done()
	return s.tuneWithSession(ctx, u, channelID, caps, clientSessionID)
}

func (s *Service) tuneWithSession(ctx context.Context, u *core.User, channelID string, caps core.ClientCaps, clientSessionID string) (result SessionInfo, resultErr error) {
	if !s.Enabled() {
		return SessionInfo{}, core.ErrNotAvailable
	}
	started := time.Now()
	tuneStarted := s.clockNow()
	attemptID := liveSessionID()
	var admitted bool
	var tunedCh Channel
	var tunedProg *Programme
	var tunedSess *session
	requestCtx := ctx
	var switchCtx context.Context
	log := s.logger().With("session", attemptID, "channel", channelID, "client", caps.ClientID, "product", caps.Product, "app", core.LiveApp(ctx))
	log.Info("live tune started")
	defer func() {
		attrs := []any{"elapsed", time.Since(started)}
		if resultErr == nil {
			log.Info("live tune ready", append(attrs, "source", result.Channel.SourceID, "analyzed", result.MediaInfo != nil)...)
			return
		}
		cancelled := errors.Is(requestCtx.Err(), context.Canceled) ||
			(switchCtx != nil && errors.Is(context.Cause(switchCtx), errDeviceSwitchSuperseded)) ||
			errors.Is(resultErr, context.Canceled)
		if cancelled {
			resultErr = context.Canceled
			log.Debug("live tune cancelled", attrs...)
		} else if errors.Is(resultErr, core.ErrPrepareSlow) || errors.Is(resultErr, core.ErrPreparing) {
			log.Debug("live tune is still preparing", attrs...)
			return
		} else {
			log.Info("live tune failed", append(attrs, Diagnose("tune", resultErr).LogAttrs()...)...)
		}
		if !admitted || u == nil || tunedCh.ID == "" ||
			(!cancelled && tunedSess != nil && errors.Is(resultErr, core.ErrNotFound) && tunedSess.isClosed()) {
			return
		}
		var snap core.PlaySession
		if tunedSess != nil {
			tunedSess.mu.Lock()
			snap = s.sessionSnapshotLocked(tunedSess, s.clockNow())
			tunedSess.mu.Unlock()
		} else {
			title := tunedCh.Name
			if tunedProg != nil && tunedProg.Item.Title != "" {
				title = tunedProg.Item.Title
			}
			snap = core.PlaySession{
				ID: attemptID, PlaybackGroup: attemptID,
				UserID: u.ID, Username: u.Username,
				ClientID: caps.ClientID, Client: caps,
				TitleName: title, StartedAt: tuneStarted,
				Decision: core.DecisionRemux, DecisionVideoCopy: true, DecisionAudioCopy: true,
				DecisionReason: "Live channel playout",
				Origin:         "Live TV",
				LiveChannel:    &core.LiveChannel{ID: tunedCh.ID, Name: tunedCh.Name, Number: tunedCh.Number},
			}
		}
		if cancelled {
			s.observePreviewCancellation(&snap)
			return
		}
		s.recordTuneFailure(requestCtx, &snap, resultErr)
	}()

	if clientSessionID == "" {
		clientSessionID = caps.ClientID
	}
	if u == nil || (s.o.CanPlay != nil && !s.o.CanPlay(u, caps.Remote, s.o.Now())) {
		return SessionInfo{}, core.ErrUnauthorized
	}
	if s.o.ConfirmAdmission != nil {
		confirmed, err := s.o.ConfirmAdmission(ctx, u, caps.Remote, s.o.Now())
		if err != nil {
			return SessionInfo{}, err
		}
		u = confirmed
	}
	ctx, switchTx := s.beginDeviceSwitch(ctx, u.ID, caps, attemptID)
	switchCtx = ctx
	defer switchTx.abort()
	if caps.Remote && s.o.RemoteUploadCap != nil {
		if limit, fromBudget := s.o.RemoteUploadCap(ctx, attemptID, caps, true, caps.MaxBitrateKbps, 0); fromBudget && limit > 0 && (caps.MaxBitrateKbps == 0 || limit < caps.MaxBitrateKbps) {
			caps.MaxBitrateKbps = limit
			caps.UploadBudgetCapKbps = limit
		}
	}
	ctx, policy, err := s.withPolicy(ctx, u)
	if err != nil {
		return SessionInfo{}, err
	}
	c, err := s.Channel(ctx, channelID)
	if err != nil {
		return SessionInfo{}, err
	}
	if c.Kind == "virtual" {
		// Cold guide preparation and source startup share the first-playlist
		// deadline: a tune waits for the schedule it is about to play.
		var cancelStartup context.CancelFunc
		ctx, cancelStartup = context.WithTimeout(ctx, 20*time.Second)
		defer cancelStartup()
	}
	c = s.personalChannel(ctx, c, u)
	ps, err := s.programmes(ctx, c, s.o.Now(), s.o.Now().Add(time.Second))
	if err != nil {
		return SessionInfo{}, err
	}
	var p *Programme
	if len(ps) > 0 {
		p = &ps[0]
	}
	pin, err := s.authorizeChannelPIN(ctx, c, p, u)
	if err != nil {
		return SessionInfo{}, err
	}
	ctx = context.WithValue(ctx, channelPINKey{}, pin)
	if !s.allowed(ctx, u, c, p) {
		return SessionInfo{}, core.ErrUnauthorized
	}
	admitted = true
	tunedCh = c
	tunedProg = p
	// Apply the viewer override only to this tune's channel copy. A channel
	// already requiring conversion remains converted for every viewer.
	if caps.LiveRecoveryEncode {
		if c.Kind != "iptv" {
			return SessionInfo{}, core.ErrNotAvailable
		}
		if !s.o.OperatorPolicy.Allows(operatorpolicy.VideoEncode) {
			return SessionInfo{}, core.ErrVideoTranscodingDisabled
		}
	}
	if c.Kind == "iptv" && (policy.Transcode || caps.LiveRecoveryEncode) {
		c.Transcode = true
	}
	if c.Kind == "virtual" && p == nil {
		return SessionInfo{}, &TuneError{Code: "no_current_programme", Stage: "schedule", cause: core.ErrNotAvailable}
	}
	copyFirst := s.copyFirstAtTune(ctx, c)
	useBroadcast := !caps.LiveRecoveryEncode && !copyFirst && s.useBroadcast(c)
	var eventProgs map[string]Programme
	if c.Kind == "iptv" {
		var ep *Programme
		c, ep, eventProgs, err = s.expandChannelForTune(ctx, c)
		if err != nil {
			return SessionInfo{}, err
		}
		if ep != nil {
			p = ep
			if !channelPINAllows(ctx, c, p) {
				pin, err = s.authorizeChannelPIN(ctx, c, p, u)
				if err != nil {
					return SessionInfo{}, err
				}
				ctx = context.WithValue(ctx, channelPINKey{}, pin)
			}
		}
		tunedCh = c
		tunedProg = p
	}
	if err := switchTx.lockAdmission(ctx, u); err != nil {
		return SessionInfo{}, err
	}
	s.nextSubscription++
	ss := &session{
		velaLive:      velaDirectLivePlayback(ctx, attemptID, c),
		channelPIN:    pin,
		tuneStartedAt: started,
		copyFirst:     copyFirst,
		info: SessionInfo{
			ID: attemptID, SubscriptionID: s.nextSubscription,
			ActivityID: liveSessionID(), ClientSessionID: clientSessionID,
			UserID: u.ID, Channel: c, Programme: p, StartedAt: s.o.Now(),
		},
		streamGrant: newMediaGrant(ctx), user: *u, caps: caps, last: s.o.Now(),
	}
	base := s.serviceContext()
	if base == nil {
		base = context.Background()
	}
	ss.ctx, ss.cancel = context.WithCancel(context.WithValue(base, channelPINKey{}, pin))
	// Probing and post-probe stream startup enforce their own bounded budgets
	// so a dead input still fails fast while a slower route that answered its
	// probe has room to open. startupCancel aborts whichever stage is running.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ss.startupCancel = cancel
	ss.view = core.PlaySession{ID: ss.info.ID, PlaybackGroup: ss.info.ID, UserID: u.ID, Username: u.Username, ClientID: caps.ClientID, Client: caps, TitleName: c.Name, StartedAt: ss.info.StartedAt, Decision: core.DecisionRemux, DecisionVideoCopy: true, DecisionAudioCopy: true, DecisionReason: "Live channel playout", Origin: "Live TV"}
	ss.view.LiveChannel = &core.LiveChannel{ID: c.ID, Name: c.Name, Number: c.Number}
	ss.view.LiveGenres = strings.Join(liveHomeTags(c, p), "\x1f")
	if p != nil {
		ss.view.Key = p.Item.Key
		ss.view.TitleName = p.Item.Title
		ss.view.Info.Duration = p.End.Sub(p.Start)
	}
	tunedSess = ss
	s.sessions[ss.info.ID] = ss
	s.noteWatchedLocked(c.ID)
	if u != nil && u.ID > 0 {
		s.noteViewerWatchedLocked(u.ID, c.ID)
	}
	s.noteSourceUsedLocked(c.SourceID)
	s.mu.Unlock()
	if c.SourceID != "" && s.hasOnDemand.Load() {
		s.wakeSourceRefresh()
	}
	ready := false
	defer func() {
		if !ready {
			_ = s.stop(ss.info.ID, u, false)
		}
	}()
	s.notifySessionsChanged()
	s.beginPersonal(c, u)
	if limiter, ok := s.o.Playback.(channelLimiter); ok {
		if joined, ok := s.o.Playback.(interface {
			JoinChannel(*core.User, core.ClientCaps, string, string) error
		}); ok && useBroadcast {
			group := "broadcast-" + c.ID
			if c.Personal != nil {
				group += "-viewer-" + strconv.FormatInt(u.ID, 10)
			}
			err = switchTx.reserve(ctx, func() error { return joined.JoinChannel(u, caps, ss.info.ID, group) })
			if errors.Is(err, core.ErrStreamLimit) && s.broadcasts.yieldIdle(nil) {
				deadline := time.NewTimer(2 * time.Second)
				tick := time.NewTicker(25 * time.Millisecond)
				defer deadline.Stop()
				defer tick.Stop()
			retryJoin:
				for {
					select {
					case <-ctx.Done():
						break retryJoin
					case <-deadline.C:
						break retryJoin
					case <-tick.C:
						err = joined.JoinChannel(u, caps, ss.info.ID, group)
						if !errors.Is(err, core.ErrStreamLimit) {
							break retryJoin
						}
					}
				}
			}
		} else {
			err = switchTx.reserve(ctx, func() error { return limiter.BeginChannel(u, caps, ss.info.ID) })
		}
		if err != nil {
			s.stop(ss.info.ID, u, false)
			return SessionInfo{}, err
		}
		ss.mu.Lock()
		if ss.closed {
			ss.mu.Unlock()
			limiter.EndChannel(ss.info.ID)
			return SessionInfo{}, core.ErrNotFound
		}
		ss.reserved = true
		ss.mu.Unlock()
	}

	// Input and output startup perform their I/O without ss.mu;
	// close can therefore cancel it through the session context instead of
	// waiting behind up to ~10s of upstream work.
	if copyFirst {
		s.sessionLog(ss).Info("live playback policy selected", "mode", PlaybackCopyFirst)
	}
	if useBroadcast {
		var relaySeed *steadyLink
		err = switchTx.retryEncoder(ctx, func() error {
			return s.startBroadcastWithRelaySeed(ctx, ss, &relaySeed)
		})
		defer relaySeed.close(s)
		if errors.Is(err, errSteadyRefused) {
			// A refused tune is an ordinary direct session: it holds its own
			// viewer reservation instead of a share of the channel output.
			err = s.reserveDirectViewer(ctx, u, caps, ss)
			if err == nil {
				err = switchTx.retryEncoder(ctx, func() error {
					seed := relaySeed
					relaySeed = nil
					return s.startIPTVSession(ctx, ss, seed)
				})
			}
		}
		if err != nil {
			s.stop(ss.info.ID, u, false)
			return SessionInfo{}, s.wrapProviderConnectionCap(ctx, c.SourceID, err)
		}
	} else {
		err = switchTx.retryEncoder(ctx, func() error { return s.startIPTVSession(ctx, ss, nil) })
		if err != nil {
			s.stop(ss.info.ID, u, false)
			return SessionInfo{}, s.wrapProviderConnectionCap(ctx, c.SourceID, err)
		}
	}
	ss.mu.Lock()
	if ss.closed {
		ss.mu.Unlock()
		return SessionInfo{}, core.ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		ss.mu.Unlock()
		return SessionInfo{}, err
	}
	if matched, ok := eventProgs[ss.inputSource.ID]; ok {
		ss.info.Programme = &matched
	}
	info := ss.info
	ss.servingProviderLocked().attachSession(&info, u.IsOwner, nil)
	tunedSrc := ss.inputSource
	tunedUser := ss.user
	tunedCaps := ss.caps
	mode := sessionPlayoutModeLocked(ss)
	if ss.relayInfo != nil {
		info.MediaInfo = ss.relayInfo
	}
	ss.mu.Unlock()
	if err := switchTx.commit(ctx, ss, nil); err != nil {
		return SessionInfo{}, err
	}
	s.emitChannelTuned(info, tunedSrc, tunedUser, tunedCaps, mode)
	info.Channel.StreamURL = ""
	info.Channel.redactArchiveSource()
	info.Channel.StreamSources = nil
	ready = true
	return info, nil
}

// TuneDirectStream tunes an ephemeral direct-URL live stream (such as a plugin
// library live tab item) through Ether's HLS passthrough and relay pipeline
// without requiring Live TV channels to exist or registering one in Live TV.
func (s *Service) TuneDirectStream(ctx context.Context, u *core.User, ds DirectStream, caps core.ClientCaps, clientSessionID string) (result SessionInfo, resultErr error) {
	ctx, done, admissionErr := s.admitWork(ctx)
	if admissionErr != nil {
		return SessionInfo{}, admissionErr
	}
	defer done()
	if !validHTTP(ds.URL) && ds.Resolve == nil {
		return SessionInfo{}, core.ErrNotAvailable
	}
	started := time.Now()
	tuneStarted := s.clockNow()
	attemptID := liveSessionID()
	title := strings.TrimSpace(ds.Title)
	if title == "" {
		title = "Live stream"
	}
	var admitted bool
	var tunedCh Channel
	var tunedSess *session
	requestCtx := ctx
	var switchCtx context.Context
	log := s.logger().With("session", attemptID, "direct_live", ds.ID, "client", caps.ClientID, "product", caps.Product)
	log.Info("direct live tune started")
	defer func() {
		attrs := []any{"elapsed", time.Since(started)}
		if resultErr != nil {
			detail := Diagnose("tune", resultErr)
			attrs = append(attrs, detail.LogAttrs()...)
			if errors.Is(requestCtx.Err(), context.Canceled) ||
				(switchCtx != nil && errors.Is(context.Cause(switchCtx), errDeviceSwitchSuperseded)) ||
				errors.Is(resultErr, context.Canceled) {
				resultErr = context.Canceled
				log.Debug("direct live tune cancelled", attrs...)
				if tunedSess != nil && caps.GuidePreview {
					tunedSess.mu.Lock()
					snap := s.sessionSnapshotLocked(tunedSess, s.clockNow())
					tunedSess.mu.Unlock()
					s.observePreviewCancellation(&snap)
				}
			} else {
				log.Info("direct live tune failed", attrs...)
				if admitted && u != nil && tunedCh.ID != "" && !(tunedSess != nil && errors.Is(resultErr, core.ErrNotFound) && tunedSess.isClosed()) {
					var snap core.PlaySession
					if tunedSess != nil {
						tunedSess.mu.Lock()
						snap = s.sessionSnapshotLocked(tunedSess, s.clockNow())
						tunedSess.mu.Unlock()
					} else {
						snap = core.PlaySession{
							ID: attemptID, PlaybackGroup: attemptID,
							UserID: u.ID, Username: u.Username,
							ClientID: caps.ClientID, Client: caps,
							TitleName: title, StartedAt: tuneStarted,
							Decision: core.DecisionRemux, DecisionVideoCopy: true, DecisionAudioCopy: true,
							DecisionReason: "Plugin live stream",
							Origin:         "Live TV",
							LiveChannel:    &core.LiveChannel{ID: tunedCh.ID, Name: tunedCh.Name},
						}
					}
					s.recordTuneFailure(requestCtx, &snap, resultErr)
				}
			}
		} else {
			log.Info("direct live tune ready", append(attrs, "analyzed", result.MediaInfo != nil)...)
		}
	}()

	if clientSessionID == "" {
		clientSessionID = caps.ClientID
	}
	if u == nil || (s.o.CanPlay != nil && !s.o.CanPlay(u, caps.Remote, s.o.Now())) {
		return SessionInfo{}, core.ErrUnauthorized
	}
	if s.o.ConfirmAdmission != nil {
		confirmed, err := s.o.ConfirmAdmission(ctx, u, caps.Remote, s.o.Now())
		if err != nil {
			return SessionInfo{}, err
		}
		u = confirmed
	}
	if ds.AllowCheck != nil {
		if err := ds.AllowCheck(ctx, u); err != nil {
			return SessionInfo{}, err
		}
	}
	ctx, switchTx := s.beginDeviceSwitch(ctx, u.ID, caps, attemptID)
	switchCtx = ctx
	defer switchTx.abort()
	if caps.Remote && s.o.RemoteUploadCap != nil {
		if limit, fromBudget := s.o.RemoteUploadCap(ctx, attemptID, caps, true, caps.MaxBitrateKbps, 0); fromBudget && limit > 0 && (caps.MaxBitrateKbps == 0 || limit < caps.MaxBitrateKbps) {
			caps.MaxBitrateKbps = limit
			caps.UploadBudgetCapKbps = limit
		}
	}

	c := Channel{
		ID:      directChannelPrefix + attemptID,
		Name:    title,
		Kind:    "iptv",
		Enabled: true,
		StreamSources: []StreamSource{{
			ID:      "direct",
			Name:    title,
			URL:     ds.URL,
			Headers: CleanInputHeaders(ds.Headers),
			Enabled: true,
		}},
	}
	admitted = true
	tunedCh = c

	if err := switchTx.lockAdmission(ctx, u); err != nil {
		return SessionInfo{}, err
	}
	s.nextSubscription++
	base := s.serviceContext()
	if base == nil {
		base = context.Background()
	}
	ss := &session{
		tuneStartedAt: started,
		ephemeral:     true,
		allowCheck:    ds.AllowCheck,
		info: SessionInfo{
			ID: attemptID, SubscriptionID: s.nextSubscription,
			ActivityID: liveSessionID(), ClientSessionID: clientSessionID,
			UserID: u.ID, Channel: c, StartedAt: s.o.Now(),
		},
		streamGrant: newMediaGrant(ctx), user: *u, caps: caps, last: s.o.Now(),
	}
	ss.ctx, ss.cancel = context.WithCancel(base)
	ss.direct = newDirectStreamState(ss.ctx, ds.URL, ds.Headers, ds.Resolve)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ss.startupCancel = cancel
	ss.view = core.PlaySession{
		ID: ss.info.ID, PlaybackGroup: ss.info.ID,
		UserID: u.ID, Username: u.Username,
		ClientID: caps.ClientID, Client: caps,
		TitleName: title, StartedAt: ss.info.StartedAt,
		Decision: core.DecisionRemux, DecisionVideoCopy: true, DecisionAudioCopy: true,
		DecisionReason: "Plugin live stream", Origin: "Live TV",
		LiveChannel: &core.LiveChannel{ID: c.ID, Name: c.Name},
	}
	tunedSess = ss
	s.sessions[ss.info.ID] = ss
	s.mu.Unlock()
	ready := false
	defer func() {
		if !ready {
			_ = s.stop(ss.info.ID, u, false)
		}
	}()
	s.notifySessionsChanged()

	if limiter, ok := s.o.Playback.(channelLimiter); ok {
		if err := switchTx.reserve(ctx, func() error { return limiter.BeginChannel(u, caps, ss.info.ID) }); err != nil {
			s.stop(ss.info.ID, u, false)
			return SessionInfo{}, err
		}
		ss.mu.Lock()
		if ss.closed {
			ss.mu.Unlock()
			limiter.EndChannel(ss.info.ID)
			return SessionInfo{}, core.ErrNotFound
		}
		ss.reserved = true
		ss.mu.Unlock()
	}

	err := s.startIPTVSession(ctx, ss, nil)
	if err != nil {
		s.stop(ss.info.ID, u, false)
		return SessionInfo{}, err
	}
	ss.mu.Lock()
	if ss.closed {
		ss.mu.Unlock()
		return SessionInfo{}, core.ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		ss.mu.Unlock()
		return SessionInfo{}, err
	}
	info := ss.info
	ss.servingProviderLocked().attachSession(&info, u.IsOwner, nil)
	tunedSrc := ss.inputSource
	tunedUser := ss.user
	tunedCaps := ss.caps
	mode := sessionPlayoutModeLocked(ss)
	if ss.relayInfo != nil {
		info.MediaInfo = ss.relayInfo
	}
	ss.mu.Unlock()
	if err := switchTx.commit(ctx, ss, nil); err != nil {
		return SessionInfo{}, err
	}
	s.emitChannelTuned(info, tunedSrc, tunedUser, tunedCaps, mode)
	info.Channel.StreamURL = ""
	info.Channel.redactArchiveSource()
	info.Channel.StreamSources = nil
	ready = true
	return info, nil
}

// LiveVideoEncoded reports the active live output, including relay escalation.
func (s *Service) LiveVideoEncoded(id string) (bool, error) {
	s.mu.Lock()
	ss := s.sessions[id]
	s.mu.Unlock()
	if ss == nil {
		return false, core.ErrNotFound
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.closed {
		return false, core.ErrNotFound
	}
	if ss.broadcast != nil {
		return true, nil
	}
	if ss.owned != nil && ss.owned.relay != nil {
		relay := ss.owned.relay
		relay.mu.Lock()
		defer relay.mu.Unlock()
		return !relay.dec.VideoCopy, nil
	}
	return false, nil
}

func (s *Service) getSession(ctx context.Context, id string, u *core.User) (*session, error) {
	s.mu.Lock()
	ss := s.sessions[id]
	s.mu.Unlock()
	if ss == nil {
		return nil, core.ErrNotFound
	}
	ctx, cancel := ss.bindContext(ctx)
	defer cancel()
	if u == nil || ss.info.UserID != u.ID || s.o.CanPlay != nil && !s.o.CanPlay(u, ss.caps.Remote, s.o.Now()) {
		return nil, core.ErrUnauthorized
	}
	ss.mu.Lock()
	shared := ss.broadcast != nil
	ephemeral := ss.ephemeral
	allowCheck := ss.allowCheck
	ss.mu.Unlock()
	if ephemeral {
		if allowCheck != nil {
			if err := allowCheck(ctx, u); err != nil {
				return nil, err
			}
		}
	} else if shared {
		ctx, err := s.broadcastPolicyContext(ctx, ss, u)
		if err != nil {
			return nil, err
		}
		if !s.broadcastTagsAllowed(ctx, ss, nil) {
			return nil, core.ErrUnauthorized
		}
	} else {
		c, err := s.Channel(ctx, ss.info.Channel.ID)
		if err != nil {
			return nil, err
		}
		c = s.personalChannel(ctx, c, u)
		ps, err := s.programmes(ctx, c, s.o.Now(), s.o.Now().Add(time.Second))
		if err != nil {
			return nil, err
		}
		var p *Programme
		if len(ps) > 0 {
			p = &ps[0]
		}
		if !s.allowed(context.WithValue(ctx, channelPINKey{}, ss.channelPIN), u, c, p) {
			return nil, core.ErrUnauthorized
		}
	}
	ss.mu.Lock()
	if ss.closed {
		ss.mu.Unlock()
		return nil, core.ErrNotFound
	}
	if !ss.ready {
		ss.mu.Unlock()
		return nil, core.ErrNotAvailable
	}
	if ss.owned != nil {
		if failure := ss.owned.tl.relayFailure(); failure != nil {
			ss.cancelWork()
			ss.closed = true
			ss.releaseClosedLocked(s, false, false)
			return nil, failure
		}
	}
	ss.user = *u
	ss.mu.Unlock()
	return ss, nil
}

// beginDelivery holds the viewer lease while an authorized manifest or segment
// request waits for the producer. The reaper uses the same registry lock.
func (s *Service) beginDelivery(r *http.Request, id string, u *core.User) (*session, func(), error) {
	ss, err := s.getSession(r.Context(), id, u)
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[id] != ss {
		return nil, nil, core.ErrNotFound
	}
	if r.Method == http.MethodHead {
		return ss, func() {}, nil
	}
	ss.lastDeliveryStart.Store(s.clockNow().UnixNano())
	ss.pendingDeliveries.Add(1)
	return ss, func() { ss.pendingDeliveries.Add(-1) }, nil
}

// Media consumption renews the lease and records playback evidence.
func (s *Service) touchMedia(ss *session) {
	ss.mu.Lock()
	first := !ss.consumed
	ss.consumed = true
	ss.mediaStarted = true
	ss.last = s.o.Now()
	// A shared passthrough timeline may have left the source this tune
	// selected; its producer records the health of what actually plays.
	shared := ss.owned != nil && ss.owned.relay == nil
	src := ss.inputSource
	ss.mu.Unlock()
	if first {
		s.sessionLog(ss).Info("live media first requested", "since_tune", s.o.Now().Sub(ss.info.StartedAt))
	}
	if !shared {
		s.recordSourceHealth(ss.info.Channel.ID, src, nil, true)
	}
}

// Caller holds ss.mu. Delivery renews only the viewer lease.
func (s *Service) renewViewerLeaseLocked(ss *session) {
	if !ss.closed {
		ss.lastControl = s.clockNow()
	}
}

func (s *Service) renewManifestLease(r *http.Request, ss *session) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if r.Method != http.MethodHead && r.Context().Err() == nil {
		s.renewViewerLeaseLocked(ss)
	}
}

// writeManifest writes the already-rendered successful response to the
// original writer and renews the lease after its full body is accepted.
func (s *Service) writeManifest(w http.ResponseWriter, r *http.Request, ss *session, body string) {
	if r.Method != http.MethodHead {
		if n, err := io.WriteString(w, body); err == nil && n == len(body) && n > 0 {
			s.renewManifestLease(r, ss)
		}
	}
}

func (s *Service) Session(ctx context.Context, id string, u *core.User) (SessionInfo, error) {
	ss, err := s.getSession(ctx, id, u)
	if err != nil {
		return SessionInfo{}, err
	}
	// Snapshot under mu, then run the programme lookup (DB/upstream)
	// without the lock so getSession/ServeSegment/close stay responsive
	// while it is in flight.
	ss.mu.Lock()
	if ss.closed {
		ss.mu.Unlock()
		return SessionInfo{}, core.ErrNotFound
	}
	gen := ss.generation
	info := ss.info
	if ss.relayInfo != nil {
		info.MediaInfo = ss.relayInfo
	}
	provider := ss.servingProviderLocked()
	channel := ss.info.Channel
	ephemeral := ss.ephemeral
	ss.mu.Unlock()
	owner := u != nil && u.IsOwner
	var usage map[providerLoginKey]int
	if owner && provider != nil {
		usage = s.localLoginUsage()
	}
	provider.attachSession(&info, owner, usage)
	info.Channel.StreamURL = ""
	info.Channel.redactArchiveSource()
	info.Channel.StreamSources = nil
	if info.Channel.Archive != nil {
		info.Channel.Archive = &ChannelArchive{Days: info.Channel.Archive.Days, Mode: info.Channel.Archive.Mode}
	}
	if ephemeral {
		return info, nil
	}
	lookupCtx, cancel := ss.bindContext(ctx)
	defer cancel()
	ps, err := s.programmes(lookupCtx, channel, s.o.Now(), s.o.Now().Add(time.Second))
	// Discard the snapshot if the session died while the lookup ran.
	ss.mu.Lock()
	stale := ss.closed || ss.generation != gen
	ss.mu.Unlock()
	if stale {
		return SessionInfo{}, core.ErrNotFound
	}
	if err == nil && len(ps) > 0 {
		info.Programme = &ps[0]
	}
	return info, err
}
func (s *Service) Sessions(ctx context.Context, u *core.User) []SessionInfo {
	s.mu.Lock()
	var ids []string
	for id := range s.sessions {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	out := []SessionInfo{}
	for _, id := range ids {
		if info, err := s.Session(ctx, id, u); err == nil {
			out = append(out, info)
		}
	}
	return out
}
func (s *Service) Stop(ctx context.Context, id string, u *core.User) error {
	return s.stop(id, u, true)
}

func (s *Service) stop(id string, u *core.User, clientStopped bool) error {
	s.mu.Lock()
	ss := s.sessions[id]
	if ss == nil {
		s.mu.Unlock()
		return core.ErrNotFound
	}
	if u == nil || ss.info.UserID != u.ID && !u.IsOwner {
		s.mu.Unlock()
		return core.ErrUnauthorized
	}
	delete(s.sessions, id)
	s.mu.Unlock()
	ss.closeWithReason(s, false, clientStopped)
	s.notifySessionsChanged()
	return nil
}

// startIPTVSession runs startIPTV on a staged copy of ss, so probing,
// upstream fetches and relay startup never hold ss.mu. On success the
// staged selection is published under ss.mu (including the input-relay
// grant, which is re-keyed from the stage to ss); if the session closed or
// changed generation meanwhile, the staged relay/grant are discarded.
func (s *Service) startIPTVSession(ctx context.Context, ss *session, relaySeed *steadyLink) error {
	ss.prepareMu.Lock()
	defer ss.prepareMu.Unlock()
	ss.mu.Lock()
	if ss.closed {
		ss.mu.Unlock()
		return core.ErrNotFound
	}
	gen := ss.generation
	stage := &session{info: ss.info, user: ss.user, caps: ss.caps, ctx: ss.ctx, copyFirst: ss.copyFirst, steadyRefused: ss.steadyRefused, ephemeral: ss.ephemeral, direct: ss.direct}
	ss.mu.Unlock()

	ctx, cancel := ss.bindContext(ctx)
	defer cancel()
	if err := ss.live(ctx); err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			if stage.broadcast != nil {
				stage.broadcast.close()
			}
			stage.owned.close()
			s.revokeInput(stage)
		}
	}()
	if err := s.startIPTV(ctx, stage, relaySeed); err != nil {
		return err
	}
	ss.mu.Lock()
	if ss.closed || ss.generation != gen {
		ss.mu.Unlock()
		return core.ErrNotFound
	}
	ss.inputURL, ss.inputSource, ss.inputHeaders = stage.inputURL, stage.inputSource, stage.inputHeaders
	ss.sniffedManifest = stage.sniffedManifest
	ss.info.MediaInfo, ss.info.ActiveSourceID = stage.info.MediaInfo, stage.info.ActiveSourceID
	ss.relayInfo = stage.relayInfo
	ss.publishOwnedLocked(stage.owned)
	ss.startDeadline = stage.startDeadline
	ss.broadcast = stage.broadcast
	replaced := s.transferInput(stage, ss)
	if ss.owned != nil && ss.owned.relay != nil && !ss.owned.relay.shared {
		ss.owned.relay.bind(ss)
	}
	published = true
	ss.mu.Unlock()
	s.inputRelay.releaseGrant(replaced)
	return nil
}

func writeStreamError(w http.ResponseWriter, err error) {
	if errors.Is(err, core.ErrVideoTranscodingDisabled) {
		http.Error(w, frontend.MsgVideoTranscodingOff, http.StatusUnprocessableEntity)
		return
	}
	var bedtime *core.ErrBedtime
	if errors.As(err, &bedtime) {
		http.Error(w, bedtime.Error(), http.StatusForbidden)
		return
	}
	var failure *TuneError
	if errors.As(err, &failure) && failure.Stage == "owned_start" {
		http.Error(w, failure.Error(), http.StatusBadGateway)
		return
	}
	code := http.StatusBadGateway
	switch err {
	case core.ErrNotFound:
		code = 404
	case core.ErrUnauthorized:
		code = 403
	case core.ErrStreamLimit:
		code = 429
	case core.ErrNotAvailable:
		w.Header().Set("Retry-After", "1")
		code = 503
	}
	http.Error(w, http.StatusText(code), code)
}

// ServePlaylist writes the shared broadcast view or the owner's unchanged
// IPTV passthrough/relay view when continuous output is disabled.
func (s *Service) ServePlaylist(w http.ResponseWriter, r *http.Request, id string, u *core.User) {
	ss, done, err := s.beginDelivery(r, id, u)
	if err != nil {
		writeStreamError(w, err)
		return
	}
	defer done()
	ss.mu.Lock()
	ss.consumed = true
	shared := ss.broadcast != nil
	archive := ss.catchUp
	ss.mu.Unlock()
	if archive != nil {
		observed := &manifestDelivery{ResponseWriter: w}
		s.serveCatchUp(observed, r, ss, archive, nil)
		if observed.delivered() {
			s.renewManifestLease(r, ss)
		}
		return
	}
	if shared {
		s.serveBroadcastPlaylist(w, r, ss)
		return
	}
	s.serveOwnedPlaylist(w, r, ss)
}
func withAuth(raw, grant string) string { return streamgrant.GrantURL(raw, grant) }

// Failover is owned by the shared input planner, which retries without changing
// the viewer's output clock.
func (s *Service) Failover(ctx context.Context, id string, u *core.User) error {
	ss, err := s.getSession(ctx, id, u)
	if err != nil {
		return err
	}
	ss.mu.Lock()
	lease := ss.broadcast
	ss.mu.Unlock()
	if lease == nil {
		return core.ErrNotAvailable
	}
	lease.broadcast.requestRetry()
	return nil
}

// startIPTVSource recognizes HLS without assuming URL suffixes (many owners
// use signed extensionless URLs). Other HTTP streams are remuxed through
// ffmpeg, whose existing input layer reconnects on network errors with bounded
// delay. Probing runs under sniffBudget/probeBudget; once the input proves
// alive, relay/timeline startup gets its own bounded startDeadline.
func (s *Service) startIPTVSource(ctx context.Context, ss *session, sniffBudget, probeBudget time.Duration, deferSilent, singleInput bool) error {
	if ss.closed {
		return core.ErrNotFound
	}
	probeStarted := time.Now()
	probeCtx, stopProbe := context.WithTimeout(ctx, probeBudget)
	defer stopProbe()
	sniffCtx, stopSniff := context.WithTimeout(probeCtx, sniffBudget)
	defer stopSniff()
	armStartBudget := func(info *core.MediaInfo) (context.Context, context.CancelFunc) {
		budget := iptvSourceStartBudget(time.Since(probeStarted))
		if info != nil {
			if v := info.Video(); v != nil && (v.Height >= 2160 || v.Width >= 3840) {
				// A 4K decoder and encoder may need several provider
				// bursts to publish the first playable cut.
				budget = iptvStartMax
			}
		}
		ss.startDeadline = time.Now().Add(budget)
		return context.WithDeadline(ctx, ss.startDeadline)
	}
	c := ss.info.Channel
	c.StreamURL = ss.inputURL
	analyze := len(ss.caps.VideoCodecs) > 0 || len(ss.caps.AudioCodecs) > 0 || ss.caps.ProbeLiveWithoutCodecs || (ss.caps.MultiviewGroup != "" && ss.caps.MaxHeight > 0) || broadcastUsesFMP4(ss.caps)
	shapeAudio := ss.caps.LiveAudioProcessing.RequestsFilters()
	probe := analyze || c.Transcode || ss.copyFirst || ss.caps.ProbeLiveInput || shapeAudio
	// A cold tune overlaps codec analysis with the prefix read. When a
	// previous tune supplied facts, verify them while the relay starts.
	facts := s.lastTuneFacts(ss)
	probeCh, probeCancel := s.startEarlyProbe(probeCtx, ss, probe && facts == nil)
	if probeCancel != nil {
		defer probeCancel()
	}
	// The sniff joins the input's provider connection, which the probe and
	// ffmpeg then read from too.
	prefix, ctype, err := s.sniffInput(sniffCtx, ss, 7)
	if err != nil {
		return Diagnose("input_sniff", err)
	}
	isHLS := strings.HasPrefix(strings.TrimSpace(string(prefix)), "#EXTM3U") || strings.Contains(strings.ToLower(ctype), "mpegurl")
	var info *core.MediaInfo
	if isHLS && !c.Transcode && !ss.copyFirst && !shapeAudio {
		if s.transcoder() != nil && probe {
			probeWaitCtx := probeCtx
			var waitCancel context.CancelFunc
			if ss.caps.BestEffortLiveStart {
				// This caller has a < 1s startup budget. Wait briefly for a
				// cached or fast probe, then proceed with HLS passthrough if
				// live ffprobe is still sampling segments.
				probeWaitCtx, waitCancel = context.WithTimeout(probeCtx, 350*time.Millisecond)
				defer waitCancel()
			}
			info, err = s.takeEarlyProbe(probeWaitCtx, ss, probeCh)
			if analyze && !ss.caps.BestEffortLiveStart {
				if err != nil {
					return Diagnose("probe", err)
				}
				if info == nil || info.Video() == nil {
					return &TuneError{Code: "no_video", Stage: "probe", cause: core.ErrNotAvailable}
				}
			}
			if err == nil && info != nil && info.Video() != nil {
				copy := *info
				copy.Duration = 0
				info = &copy
				ss.info.MediaInfo = info
				if deferSilent && !liveInputHasAudio(info) {
					return errSilentInput
				}
				if analyze {
					// A playlist is a transport, not evidence that its codecs are
					// playable. MPEG-2/MP2 HLS needs conversion on Apple TV too,
					// and clients that only play fMP4 cannot consume MPEG-TS HLS.
					dec := s.transcoder().Decide(*info, ss.caps, core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1})
					needsFMP4 := broadcastUsesFMP4(ss.caps) && !strings.EqualFold(info.Container, "mp4") && !strings.EqualFold(info.Container, "fmp4")
					if !dec.VideoCopy || !dec.AudioCopy || info.Video().Codec == "hevc" || needsFMP4 || ctx.Value(dvrTuneKey{}) != nil {
						startCtx, stopStart := armStartBudget(info)
						defer stopStart()
						return s.startIPTVRelay(startCtx, ss, *info)
					}
				}
			}
		}
		_, stopStart := armStartBudget(nil)
		stopStart()
		ss.owned = s.acquirePassthrough(ctx, ss)
		s.sessionLog(ss).Info("live playback path selected", "path", "hls_passthrough", "analyzed", ss.info.MediaInfo != nil)
		return nil
	}
	if s.transcoder() == nil {
		return core.ErrNotAvailable
	}
	if facts != nil && len(prefix) > 0 && prefix[0] == 0x47 {
		startCtx, stopStart := armStartBudget(&facts.Info)
		defer stopStart()
		if used, err := s.startFromTuneFacts(startCtx, probeCtx, ss, facts, deferSilent); used {
			return err
		}
	}
	// The live probe's two sample windows (2s and 3s) start before
	// the provider redirect completes. If the first window was lost
	// waiting for TS bytes, give a failed probe one fresh sample on the
	// already open relay. Never delay failover or a best-effort tune.
	lateTS := singleInput && len(prefix) > 0 && prefix[0] == 0x47 && time.Since(probeStarted) >= 2*time.Second
	info, err = s.takeEarlyProbe(probeCtx, ss, probeCh)
	if err != nil && lateTS && probeCh != nil && !ss.caps.BestEffortLiveStart && ctx.Err() == nil {
		switch Diagnose("probe", err).Code {
		case "timeout", "source_unavailable":
			retryCtx, cancel := context.WithTimeout(ctx, liveSampleBudget)
			info, err = s.probeSessionInput(retryCtx, ss)
			cancel()
		}
	}
	if err != nil {
		return Diagnose("probe", err)
	}
	if info == nil {
		return &TuneError{Code: "no_video", Stage: "probe", cause: core.ErrNotAvailable}
	}
	copy := *info
	copy.Duration = 0
	ss.info.MediaInfo = &copy
	if deferSilent && !liveInputHasAudio(info) {
		return errSilentInput
	}
	startCtx, stopStart := armStartBudget(&copy)
	defer stopStart()
	return s.startIPTVRelay(startCtx, ss, copy)
}

type probeResult struct {
	info *core.MediaInfo
	err  error
}

// startEarlyProbe begins codec analysis before the prefix read when this
// tune will need it. Direct HLS without a codec decision does not probe.
func (s *Service) startEarlyProbe(ctx context.Context, ss *session, need bool) (<-chan probeResult, context.CancelFunc) {
	if !need || s.transcoder() == nil {
		return nil, nil
	}
	ch := make(chan probeResult, 1)
	probeCtx, cancel := context.WithCancel(ctx)
	go func() {
		info, err := s.probeSessionInput(probeCtx, ss)
		ch <- probeResult{info, err}
	}()
	return ch, cancel
}

func (s *Service) takeEarlyProbe(ctx context.Context, ss *session, ch <-chan probeResult) (*core.MediaInfo, error) {
	if ch == nil {
		return s.probeSessionInput(ctx, ss)
	}
	select {
	case r := <-ch:
		return r.info, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// waitOwnedRelayStart waits for a relay timeline's first playlist. If the
// outer budget expires while at least one segment is already pending, it lets
// the timeline's bounded startup depth wait finish rather than failing a
// live stream that is about to publish.
func waitOwnedRelayStart(parent, deadlineCtx context.Context, lease *ownedLease, segments int) error {
	if segments > 1 {
		lease.tl.requestOpeningWindow(segments)
	}
	err := lease.tl.waitStartedSegments(deadlineCtx, segments)
	if errors.Is(err, context.DeadlineExceeded) && parent.Err() == nil && lease.tl.hasPending() {
		gctx, cancel := context.WithTimeout(parent, lease.tl.startWaitRemaining()+2*ownedTick)
		defer cancel()
		err = lease.tl.waitStartedSegments(gctx, segments)
	}
	return err
}

// awaitOwnedStart holds the tune until a Direct session's owned timeline has
// its first playlist. An Apple player hangs a live item for good when the
// first playlist response takes a target duration, so the wait for the
// first playable segments belongs to the tune.
func (s *Service) awaitOwnedStart(ctx context.Context, ss *session) error {
	ss.mu.Lock()
	lease := ss.owned
	deadline := ss.startDeadline
	ss.mu.Unlock()
	if lease == nil {
		return nil
	}
	parentCtx := ctx
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	segments := 1
	if browserRelayStartup(ss.caps) {
		segments = browserOpeningSegments
	}
	var err error
	if lease.relay != nil {
		err = waitOwnedRelayStart(parentCtx, ctx, lease, segments)
	} else {
		err = lease.tl.waitStartedSegments(ctx, segments)
		if errors.Is(err, errNeedsRelay) {
			if lease, err = s.passthroughToRelay(ctx, ss); err == nil {
				err = waitOwnedRelayStart(parentCtx, ctx, lease, segments)
			}
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		// The tune budget passed without one segment from the source.
		var first error
		if lease != nil && lease.relay != nil {
			if lease.relay.openingBusy.Load() && !lease.tl.hasPending() && !lease.tl.started() {
				return Diagnose("relay_start", transcode.ErrTooManyTranscodes)
			}
			first, _ = lease.relay.openingFailure()
		}
		return ownedStartError("timeout", err, first)
	}
	return err
}

// serveOwnedPlaylist reads the current snapshot. Normal tunes prime the
// timeline before handing out its URL, so the media request never waits for ingest.
func (s *Service) serveOwnedPlaylist(w http.ResponseWriter, r *http.Request, ss *session) {
	ss.mu.Lock()
	lease := ss.owned
	ss.mu.Unlock()
	if lease == nil {
		writeStreamError(w, core.ErrNotFound)
		return
	}
	prefix := "/livetv/sessions/" + ss.info.ID + "/0/"
	master := &manifestDelivery{ResponseWriter: w}
	if serveLiveCaptionMaster(master, r, ss, lease.tl, prefix) {
		if master.delivered() {
			s.renewManifestLease(r, ss)
		}
		return
	}
	body, window := lease.tl.renderSnapshot(func(seq int64, ext string) string {
		return withAuth(prefix+"relay/"+strconv.FormatInt(seq, 10)+"."+ext, ss.streamGrant)
	}, func(name string) string {
		return withAuth(prefix+"resource/"+name, ss.streamGrant)
	}, ss.caps.Protocol == "vela")
	if ss.caps.Protocol == "vela" && window.LiveEdgeSeconds > window.Anchor.WindowStartSeconds {
		writeLiveAnchor(w, window)
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodHead {
		if n, err := w.Write(body); err == nil && n == len(body) && n > 0 {
			s.renewManifestLease(r, ss)
		}
	}
}

// passthroughToRelay moves a passthrough session whose provider variants
// cannot ride one owned timeline (demuxed audio renditions) onto the relay,
// before its first playlist is served.
func (s *Service) passthroughToRelay(ctx context.Context, ss *session) (*ownedLease, error) {
	ss.prepareMu.Lock()
	defer ss.prepareMu.Unlock()
	ss.mu.Lock()
	lease, info := ss.owned, ss.info.MediaInfo
	ss.mu.Unlock()
	if lease != nil && lease.relay != nil {
		return lease, nil
	}
	if s.transcoder() == nil {
		return nil, core.ErrNotAvailable
	}
	if s.sessionGrant(ss) == nil {
		ss.mu.Lock()
		src, headers := ss.inputSource, ss.inputHeaders
		ss.mu.Unlock()
		if err := s.grantInputForContext(ctx, ss, src, headers, true, s.latencyPolicy().TargetLatency()); err != nil {
			return nil, err
		}
		// On success the shared relay transfers this grant to its producer.
		defer s.revokeInput(ss)
	}
	if info == nil {
		probed, err := s.probeSessionInput(ctx, ss)
		if err != nil {
			return nil, err
		}
		if probed == nil || probed.Video() == nil {
			return nil, &TuneError{Code: "no_video", Stage: "probe", cause: core.ErrNotAvailable}
		}
		copy := *probed
		copy.Duration = 0
		info = &copy
	}
	dec, cut, _ := s.relayPlan(ss, *info)
	next, err := s.startOwnedRelay(ctx, ss, *info, relayCaps(ss.caps), dec, cut)
	if err != nil {
		return nil, Diagnose("relay_start", err)
	}
	output := liveRelayInfo(*info, dec)
	ss.mu.Lock()
	if ss.closed {
		ss.mu.Unlock()
		next.close()
		return nil, core.ErrNotFound
	}
	old := ss.owned
	ss.relayInfo, ss.info.MediaInfo = &output, info
	ss.publishOwnedLocked(next)
	ss.mu.Unlock()
	old.close()
	s.sessionLog(ss).Info("live playback path selected", "path", "relay", "reason", "provider variants need remux")
	return next, nil
}

// ServeRelaySegment serves segment n of the session's owned timeline (or of
// its shared broadcast).
func (s *Service) ServeRelaySegment(w http.ResponseWriter, r *http.Request, id string, n int, u *core.User) {
	ss, done, err := s.beginDelivery(r, id, u)
	if err != nil {
		writeStreamError(w, err)
		return
	}
	defer done()
	ss.mu.Lock()
	shared := ss.broadcast != nil
	fmp4 := broadcastUsesFMP4(ss.caps)
	lease := ss.owned
	archive := ss.catchUp
	ss.mu.Unlock()
	if archive != nil {
		s.serveCatchUp(w, r, ss, archive, &n)
		return
	}
	if shared {
		if n == transcode.InitSegment {
			s.serveBroadcastInit(w, r, ss, r.URL.Path)
			return
		}
		if n < 0 {
			writeStreamError(w, core.ErrNotFound)
			return
		}
		if fmp4 || strings.HasSuffix(strings.ToLower(r.URL.Path), ".m4s") {
			s.serveBroadcastFMP4(w, r, ss, int64(n))
			return
		}
		s.serveBroadcastTS(w, r, ss, int64(n))
		return
	}
	if lease == nil || n < 0 {
		writeStreamError(w, core.ErrNotFound)
		return
	}
	seg, paced, err := lease.tl.segment(r.Context(), int64(n))
	if err != nil {
		writeStreamError(w, err)
		return
	}
	if r.Method != http.MethodHead {
		s.touchMedia(ss)
	}
	ctype := "video/mp2t"
	if seg.ext == "m4s" {
		ctype = "video/mp4"
	}
	core.SetMediaPaced(w, paced)
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(seg.data)))
	w.Header().Set("Cache-Control", "private, max-age=60")
	armWriteDeadline(w)
	observed := s.observeRequestedMedia(w, r, ss)
	defer observed.done()
	observed.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = observed.Write(seg.data)
	}
}

// TranscodeFor is unused by shared broadcasts: decoder retries are owned by
// their planner and never swap a viewer's encoder input.
func (s *Service) TranscodeFor(string) (core.HLSSession, bool) { return nil, false }

// sessionLivenessLocked evaluates ss under the shared core liveness rule.
// Caller holds ss.mu.
func (s *Service) sessionLivenessLocked(ss *session, now time.Time) core.SessionLiveness {
	started := ss.info.StartedAt
	if started.IsZero() {
		started = ss.last
	}
	in := core.SessionLivenessInput{
		Closed:         ss.closed,
		StartedAt:      started,
		OpenedAt:       started,
		IsLive:         true,
		ActiveReads:    ss.activeReads.Load(),
		AbandonedAfter: 20 * time.Second,
		IdleTimeout:    30 * time.Second,
	}
	if ss.mediaStarted {
		in.LastMediaAt = ss.last
		in.MediaBytes = max(int64(1), ss.bytesServed)
	}
	liveness := core.EvaluateSessionLiveness(in, now)
	deliveryPending := false
	if ss.pendingDeliveries.Load() > 0 {
		manager, _ := s.transcoder().(*transcode.Manager)
		deliveryPending = now.Sub(time.Unix(0, ss.lastDeliveryStart.Load())) <= manager.SegmentDeliveryTimeout()
	}
	// Player observations and completed deliveries renew the viewer lease
	// independently of playback accounting.
	if !ss.closed && (deliveryPending ||
		!ss.lastControl.IsZero() && now.Sub(ss.lastControl) <= in.IdleTimeout) {
		liveness.Expired = false
	}
	return liveness
}

// ViewingSessions reports one trusted reservation unit per live viewer. It is
// used by ordinary playback's limit accounting, including HLS passthrough
// viewers that do not own an ffmpeg/source session.
func (s *Service) ViewingSessions() []*core.PlaySession {
	s.mu.Lock()
	list := make([]*session, 0, len(s.sessions))
	for _, ss := range s.sessions {
		list = append(list, ss)
	}
	s.mu.Unlock()
	now := s.o.Now()
	out := make([]*core.PlaySession, 0, len(list))
	var usage map[providerLoginKey]int
	if len(list) > 0 {
		usage = s.localLoginUsage()
	}
	for _, ss := range list {
		var p core.PlaySession
		if ss.mu.TryLock() {
			p = s.sessionSnapshotLockedWithUsage(ss, now, usage)
			ss.mu.Unlock()
		} else {
			// Startup I/O holds ss.mu: never block monitoring.
			p = ss.view
			p.Liveness = core.SessionLivenessStarting
			if ss.activeReads.Load() > 0 {
				p.Liveness = core.SessionLivenessPlaying
			}
		}
		out = append(out, &p)
	}
	return out
}

func isHandoverLiveSession(old *session, userID int64, caps core.ClientCaps, callerHandover bool) bool {
	if old.info.UserID != userID || caps.ClientID == "" || old.caps.ClientID != caps.ClientID {
		return false
	}
	if caps.MultiviewGroup != "" && old.caps.MultiviewGroup == caps.MultiviewGroup && old.caps.MultiviewTile == caps.MultiviewTile {
		return true
	}
	return callerHandover && caps.MultiviewGroup == "" && old.caps.MultiviewGroup == ""
}

func (s *Service) activeStreamCountLocked(userID int64, incomingGroup, clientID string, playbackSessions []*core.PlaySession, handoverIDs map[string]bool) int {
	count := 0
	mvGroups := map[string]bool{}
	for _, ss := range s.sessions {
		if ss.info.UserID != userID || handoverIDs[ss.info.ID] {
			continue
		}
		if g := ss.caps.MultiviewGroup; g != "" {
			if incomingGroup != "" && g == incomingGroup {
				continue
			}
			if !mvGroups[g] {
				mvGroups[g] = true
				count++
			}
			continue
		}
		count++
	}
	for _, ps := range playbackSessions {
		if core.SessionCountsForLimit(ps) && ps.UserID == userID && ps.PlaybackGroup == "" {
			if clientID != "" && ps.ClientID == clientID {
				continue
			}
			count++
		}
	}
	return count
}

func (s *Service) sourceConnectionsInUse(sourceID string) int {
	if sourceID == "" {
		return 0
	}
	return s.inputRelay.taps.inUse(sourceID)
}

func (s *Service) providerConnectionCapError(sourceID string, maxConns, inUse int, cause error) error {
	if cause == nil {
		cause = ErrProviderBusy
	}
	name := ""
	if sourceID != "" {
		if e, err := s.sourceEntry(s.serviceContext(), sourceID); err == nil {
			name = strings.TrimSpace(e.name)
			if maxConns <= 0 {
				maxConns = e.limit
			}
		}
	}
	if maxConns > 0 && inUse < maxConns {
		inUse = maxConns
	}
	return &core.ProviderConnectionCapError{
		Provider: name,
		Max:      maxConns,
		InUse:    inUse,
		Cause:    cause,
	}
}

func (s *Service) wrapProviderConnectionCap(ctx context.Context, sourceID string, err error) error {
	if err == nil || !errors.Is(err, ErrProviderBusy) {
		return err
	}
	var existing *core.ProviderConnectionCapError
	if errors.As(err, &existing) {
		return err
	}
	maxConns := s.sourceConnectionLimit(ctx, sourceID)
	inUse := s.sourceConnectionsInUse(sourceID)
	return s.providerConnectionCapError(sourceID, maxConns, inUse, err)
}
