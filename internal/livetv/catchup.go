package livetv

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type CatchUpRequest = frontend.CatchUpRequest
type CatchUpInfo = frontend.CatchUpInfo
type CatchUpError = frontend.CatchUpError

var ErrInvalidCatchUpRange = frontend.ErrInvalidCatchUpRange

func archiveUnavailable() error { return &CatchUpError{Code: "catchup_unavailable"} }

func archiveIdentity(info CatchUpInfo) *core.PlaybackArchive {
	return &core.PlaybackArchive{
		ChannelID: info.ChannelID, ProgrammeID: info.ProgrammeID,
		Start: info.Start.UTC(), End: info.End.UTC(),
	}
}

type catchUpSession struct {
	provider       *providerChange
	previous       []*catchUpSession
	retryAt        time.Time
	inputMu        sync.Mutex
	input          *catchUpInput
	inputClaimed   bool
	inputClosed    bool
	inputPaused    bool
	preferredInput string
	info           CatchUpInfo
	hls            core.HLSSession
}

func (s *Service) catchUpSelection(ctx context.Context, u *core.User, c Channel, req CatchUpRequest, now time.Time) (CatchUpInfo, error) {
	info := CatchUpInfo{ChannelID: c.ID, Title: c.Name, Start: req.Start, StartOver: req.StartOver, DASH: req.DASH}
	if req.DASH && req.StartOver {
		return info, ErrInvalidCatchUpRange
	}
	if !s.allowedProgramme(ctx, u, c, nil) {
		return info, core.ErrUnauthorized
	}
	days := min(c.ArchiveDays(), 30)
	if days <= 0 {
		return info, &CatchUpError{Code: "catchup_not_supported"}
	}
	earliest := now.Add(-time.Duration(days) * 24 * time.Hour)
	if req.ProgrammeID != "" {
		stamp, ok := strings.CutPrefix(req.ProgrammeID, c.ID+"-")
		startMS, err := strconv.ParseInt(stamp, 10, 64)
		if !ok || err != nil {
			return info, core.ErrNotFound
		}
		at := time.UnixMilli(startMS)
		if at.Before(earliest) || at.After(now) {
			return info, &CatchUpError{Code: "catchup_outside_archive", ArchiveDays: days, EarliestAt: earliest.UTC()}
		}
		p, found, err := s.programmeAt(ctx, c, at)
		if err != nil {
			return info, err
		}
		if !found || p.ID != req.ProgrammeID {
			return info, core.ErrNotFound
		}
		if !s.allowedProgramme(ctx, u, c, &p) {
			return info, core.ErrUnauthorized
		}
		info.ProgrammeID, info.Title, info.Start, info.ProgrammeEnd = p.ID, p.Item.Title, p.Start, p.End
		if info.ProgrammeEnd.After(now) != req.StartOver {
			return info, ErrInvalidCatchUpRange
		}
		info.End = info.ProgrammeEnd
	} else {
		if req.Start.IsZero() || req.Duration <= 0 || req.StartOver {
			return info, ErrInvalidCatchUpRange
		}
		info.End = req.Start.Add(req.Duration)
		if req.ClampStart && info.Start.Before(earliest) && info.End.After(earliest) {
			info.Start = earliest
		}
		// Explicit padding still obeys the programme policy at the selected time.
		p, ok, err := s.programmeAt(ctx, c, info.Start)
		if err != nil {
			return info, err
		}
		if ok && !s.allowedProgramme(ctx, u, c, &p) {
			return info, core.ErrUnauthorized
		}
		if ok && p.Item.Title != "" {
			info.Title = p.Item.Title
		}
	}
	if info.Start.Before(earliest) || info.Start.After(now) {
		return info, &CatchUpError{Code: "catchup_outside_archive", ArchiveDays: days, EarliestAt: earliest.UTC()}
	}
	if info.End.After(now) {
		info.End = now
	}
	if !info.End.After(info.Start) {
		return info, archiveUnavailable()
	}
	if req.InitialOffset < 0 || req.InitialOffset >= info.End.Sub(info.Start) || req.StartOver && req.InitialOffset > 0 {
		return info, ErrInvalidCatchUpRange
	}
	info.Origin = req.InitialOffset
	return info, nil
}

func (s *Service) RecordCatchUpPlaybackFailure(ctx context.Context, viewer *core.Viewer, caps core.ClientCaps, title string, err error) {
	if viewer == nil {
		return
	}
	id := liveSessionID()
	s.recordCatchUpPlaybackFailure(ctx, core.PlaySession{
		ID: id, PlaybackGroup: id, UserID: viewer.ID, Username: viewer.Username,
		ClientID: caps.ClientID, Client: caps, TitleName: title, StartedAt: s.clockNow(), Origin: "Catch-up",
	}, err)
}

func (s *Service) recordCatchUpPlaybackFailure(ctx context.Context, view core.PlaySession, err error) {
	if err == nil || view.Client.NoPlaybackTelemetry || core.IsBackgroundAnalysis(ctx) || core.IsPlaybackProbe(ctx) {
		return
	}
	view.TitleName = cmp.Or(view.TitleName, view.Origin)
	view.Experience = &core.PlayExperience{Requested: true, RequestedAt: view.StartedAt, StartFailure: logredact.String(err.Error())}
	s.observePlaybackFailure(ctx, &view, "")
}

// StartCatchUp opens a provider archive through the IPTV input relay and
// returns a session ID for ServePlaylist, ServeRelaySegment, SeekCatchUp and Stop.
func (s *Service) StartCatchUp(ctx context.Context, u *core.User, req CatchUpRequest, caps core.ClientCaps, clientSessionID string) (_ CatchUpInfo, resultErr error) {
	ctx, done, admissionErr := s.admitWork(ctx)
	if admissionErr != nil {
		return CatchUpInfo{}, admissionErr
	}
	defer done()
	now := s.clockNow()
	var view core.PlaySession
	attemptViewer := u
	defer func() {
		if resultErr == nil {
			return
		}
		if view.ID == "" {
			s.RecordCatchUpPlaybackFailure(ctx, attemptViewer, caps, "", resultErr)
		} else {
			s.recordCatchUpPlaybackFailure(ctx, view, resultErr)
		}
	}()
	if !s.Enabled() {
		return CatchUpInfo{}, core.ErrNotAvailable
	}
	if u == nil || s.o.CanPlay != nil && !s.o.CanPlay(u, caps.Remote, now) {
		return CatchUpInfo{}, core.ErrUnauthorized
	}
	if s.o.ConfirmAdmission != nil {
		var err error
		u, err = s.o.ConfirmAdmission(ctx, u, caps.Remote, now)
		if err != nil {
			return CatchUpInfo{}, err
		}
	}
	attemptID := liveSessionID()
	ctx, switchTx := s.beginDeviceSwitch(ctx, u.ID, caps, attemptID)
	defer switchTx.abort()
	ctx, policy, err := s.withPolicy(ctx, u)
	if err != nil {
		return CatchUpInfo{}, err
	}
	c, err := s.Channel(ctx, req.ChannelID)
	if err != nil {
		return CatchUpInfo{}, err
	}
	info, err := s.catchUpSelection(ctx, u, c, req, now)
	if err != nil {
		return CatchUpInfo{}, err
	}
	if req.ProgrammeID == "" && policy.needsProgramme(u) {
		programmes, err := s.programmes(ctx, c, info.Start, info.End)
		if err != nil {
			return CatchUpInfo{}, err
		}
		for _, p := range programmes {
			if !s.allowedProgramme(ctx, u, c, &p) {
				return CatchUpInfo{}, core.ErrUnauthorized
			}
		}
	}
	c.Transcode = c.Transcode || policy.Transcode
	info.ID = attemptID
	view = core.PlaySession{
		ID: info.ID, PlaybackGroup: info.ID, UserID: u.ID, Username: u.Username,
		ClientID: caps.ClientID, Client: caps, TitleName: info.Title, StartedAt: now, Origin: "Catch-up", Archive: archiveIdentity(info),
	}
	if caps.Remote && s.o.RemoteUploadCap != nil {
		if limit, fromBudget := s.o.RemoteUploadCap(ctx, info.ID, caps, true, caps.MaxBitrateKbps, 0); fromBudget && limit > 0 && (caps.MaxBitrateKbps == 0 || limit < caps.MaxBitrateKbps) {
			caps.MaxBitrateKbps = limit
			caps.UploadBudgetCapKbps = limit
		}
	}
	view.Client = caps
	if clientSessionID == "" {
		clientSessionID = caps.ClientID
	}
	if err := switchTx.lockAdmission(ctx, u); err != nil {
		return CatchUpInfo{}, err
	}
	s.nextSubscription++
	ss := &session{
		velaLive:      velaDirectLivePlayback(ctx, info.ID, c),
		tuneStartedAt: now, archiveInput: true, ephemeral: true, streamGrant: newMediaGrant(ctx), user: *u, caps: caps, last: now,
		info: SessionInfo{ID: info.ID, SubscriptionID: s.nextSubscription, ActivityID: liveSessionID(),
			ClientSessionID: clientSessionID, UserID: u.ID, Channel: c, StartedAt: now},
		view: view,
	}
	ss.allowCheck = func(ctx context.Context, viewer *core.User) error {
		ch, err := s.Channel(ctx, c.ID)
		if err != nil {
			return err
		}
		ctx, _, err = s.withPolicy(ctx, viewer)
		if err != nil {
			return err
		}
		p, found, err := s.programmeAt(ctx, ch, info.Start)
		if err != nil {
			return err
		}
		var programme *Programme
		if found {
			programme = &p
		}
		if !s.allowedProgramme(ctx, viewer, ch, programme) {
			return core.ErrUnauthorized
		}
		return nil
	}
	ss.ctx, ss.cancel = context.WithCancel(s.serviceContext())
	s.sessions[info.ID] = ss
	s.mu.Unlock()
	started := false
	defer func() {
		if !started {
			_ = s.Stop(ctx, info.ID, u)
		}
	}()
	s.notifySessionsChanged()
	if limiter, ok := s.o.Playback.(channelLimiter); ok {
		if err := switchTx.reserve(ctx, func() error { return limiter.BeginChannel(u, caps, info.ID) }); err != nil {
			return CatchUpInfo{}, err
		}
		ss.mu.Lock()
		if ss.closed {
			ss.mu.Unlock()
			limiter.EndChannel(info.ID)
			return CatchUpInfo{}, core.ErrNotFound
		}
		ss.reserved = true
		ss.mu.Unlock()
	}
	opened, err := s.openCatchUp(ctx, ss, info)
	if err != nil {
		return CatchUpInfo{}, err
	}
	if err := switchTx.commit(ctx, ss, opened); err != nil {
		opened.close(s)
		return CatchUpInfo{}, err
	}
	started = true
	return opened.info, nil
}

type catchUpInput struct {
	stage *session
	url   string
	trim  time.Duration
	probe *core.MediaInfo
}

func (input *catchUpInput) release(s *Service) {
	s.revokeInput(input.stage)
}

// openCatchUpInput uses the existing live ranking to break equal priorities.
// A range reopened within a playback session first tries its last good input.
func (s *Service) openCatchUpInput(ctx context.Context, ss *session, info CatchUpInfo, offset time.Duration, preferred string, probe bool) (*catchUpInput, error) {
	ctx, cancel := ss.bindContext(ctx)
	defer cancel()
	deadline := time.Now().Add(20*time.Second + s.stabilityReserve(ss.info.Channel))
	ctx, timeout := context.WithDeadline(ctx, deadline)
	defer timeout()
	deadline, _ = ctx.Deadline()

	c := ss.info.Channel
	start := info.Start.Add(info.Origin + offset)
	duration := info.End.Sub(start)
	now := ss.tuneStartedAt
	priorities := make(map[string]int, len(c.StreamSources))
	for _, input := range c.StreamSources {
		priorities[input.ID] = input.Priority
	}
	candidates := s.orderedSourceCandidates(c)
	candidates = slices.DeleteFunc(candidates, func(input StreamSource) bool {
		days := c.archiveForInput(input).days()
		return days <= 0 || start.Before(now.Add(-time.Duration(min(days, 30))*24*time.Hour))
	})
	slices.SortStableFunc(candidates, func(a, b StreamSource) int {
		if a.ID == preferred {
			if b.ID == preferred {
				return 0
			}
			return -1
		}
		if b.ID == preferred {
			return 1
		}
		return cmp.Compare(priorities[a.ID], priorities[b.ID])
	})

	lastErr := archiveUnavailable()
	for i, input := range candidates {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Leave time for the other covering inputs if this provider stalls.
		budget := time.Until(deadline) / time.Duration(len(candidates)-i)
		attempt, stop := context.WithTimeout(ctx, budget)
		opened, err := s.openCatchUpCandidate(attempt, ss, input, *c.archiveForInput(input), start, duration, probe)
		stop()
		if err == nil {
			if ctx.Err() != nil {
				opened.release(s)
				return nil, ctx.Err()
			}
			return opened, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// Range URLs for minute-based providers round down, with the encoder
// trimming the fractional minute from the selected input.
func (s *Service) openCatchUpCandidate(ctx context.Context, ss *session, src StreamSource, archive streamArchive, start time.Time, duration time.Duration, probe bool) (*catchUpInput, error) {
	c := ss.info.Channel
	raw, err := s.streamArchiveURL(ctx, src, archive, start, duration)
	var trim time.Duration
	if err == nil && (archive.Mode == "xtream" || archive.Mode == "xc") && strings.Contains(raw, "/timeshift/") {
		// The provider accepts minute timestamps. Ask for the enclosing
		// range and discard the leading partial minute at the encoder.
		rounded := start.Truncate(time.Minute)
		trim = start.Sub(rounded)
		if trim > 0 {
			raw, err = s.streamArchiveURL(ctx, src, archive, rounded, duration+trim)
		}
	}
	if err != nil {
		return nil, archiveUnavailable()
	}
	src.AuthSourceID = archive.SourceID
	src.archive = nil
	liveInput := src
	src.URL = raw
	headers, err := s.upstreamHeaders(ctx, c, src)
	if err != nil {
		return nil, archiveUnavailable()
	}
	stage := &session{archiveInput: true, info: ss.info, caps: ss.caps, ctx: ss.ctx, inputSource: liveInput, inputURL: raw, inputHeaders: headers}
	opened := &catchUpInput{stage: stage, trim: trim}
	ready := false
	defer func() {
		if !ready {
			opened.release(s)
		}
	}()
	if err := s.withProviderCapacity(ctx, c, src, func(admitCtx context.Context) error {
		return s.grantInputForContext(admitCtx, stage, src, headers, true, s.latencyPolicy().TargetLatency())
	}); err != nil {
		return nil, s.catchUpSourceError(ctx, archive.SourceID, err)
	}
	prefix, _, err := s.sniffInput(ctx, stage, 7)
	if err != nil || len(prefix) == 0 {
		return nil, s.catchUpSourceError(ctx, archive.SourceID, err)
	}
	opened.url, err = s.relayInput(stage)
	if err != nil {
		return nil, s.catchUpSourceError(ctx, archive.SourceID, err)
	}
	if probe {
		opened.probe, err = s.probeSessionInput(ctx, stage)
		if err != nil || opened.probe == nil || !opened.probe.HasPlayableMedia() {
			return nil, s.catchUpSourceError(ctx, archive.SourceID, err)
		}
	}
	ready = true
	return opened, nil
}

func (s *Service) enableCatchUpPlayback(input *catchUpInput) {
	s.inputRelay.mu.Lock()
	grant := s.inputRelay.bySess[input.stage]
	s.inputRelay.mu.Unlock()
	if grant != nil {
		grant.mu.Lock()
		tap := grant.tap
		grant.mu.Unlock()
		if tap != nil {
			tap.mu.Lock()
			tap.finitePlayback = true
			tap.cond.Broadcast()
			tap.mu.Unlock()
		}
	}
}

func (s *Service) openCatchUp(ctx context.Context, ss *session, info CatchUpInfo) (*catchUpSession, error) {
	tc := s.transcoder()
	if tc == nil {
		return nil, core.ErrNotAvailable
	}
	input, err := s.openCatchUpInput(ctx, ss, info, 0, "", true)
	if err != nil {
		return nil, err
	}
	opened := &catchUpSession{info: info, input: input, preferredInput: input.stage.inputSource.ID}
	if g := s.sessionGrant(input.stage); g != nil {
		opened.provider = &providerChange{active: g.provider}
	}
	ready := false
	defer func() {
		if !ready {
			opened.close(s)
		}
	}()
	probe := input.probe
	s.enableCatchUpPlayback(input)
	probe.Duration = info.End.Sub(info.Start) - info.Origin
	probe.Keyframes = nil
	dec, cut, _ := s.relayPlan(input.stage, *probe)
	info.MediaGeneration = randomID()
	info.Decision = dec
	opened.info = info
	protocol := core.ProtocolHLS
	if info.DASH {
		protocol = core.ProtocolDASH
		dec.Container = transcode.ContainerFMP4
		opened.info.Decision = dec
	}
	// Plex reloads HLS and can open a fresh range for an unbuffered seek.
	// Start-over stitches provider ranges, and continuous TS consumers
	// read a single snapshot, so keep their existing playlist contract.
	opened.hls, err = tc.StartHLS(ss.ctx, core.HLSRequest{
		SessionID: info.ID + "-" + info.MediaGeneration, MediaGeneration: info.MediaGeneration, InputURL: input.url,
		Info: *probe, Decision: dec, SegmentDuration: cut, Protocol: protocol, ArchiveInput: true, OpenArchiveRange: opened.openRange(s, ss), NoVideoTranscode: ss.caps.NoVideoTranscode,
		MeasuredArchive: !info.StartOver && ss.caps.Protocol == "plex",
	})
	if err != nil {
		if errors.Is(err, frontend.ErrTooManyTranscodes) || errors.Is(err, frontend.ErrTranscodeCapacity) || errors.Is(err, frontend.ErrVideoTranscodingDisabled) {
			return nil, err
		}
		return nil, Diagnose("catchup_output", err)
	}
	ready = true
	return opened, nil
}

// openRange lets an HLS segment seek re-tune without changing the playlist
// or its media generation. Each run owns exactly one relay grant.
func (c *catchUpSession) openRange(s *Service, ss *session) core.ArchiveRangeOpener {
	return func(ctx context.Context, offset time.Duration) (core.ArchiveRangeInput, error) {
		c.inputMu.Lock()
		defer c.inputMu.Unlock()
		if c.inputClosed || c.inputPaused || ctx.Err() != nil {
			return core.ArchiveRangeInput{}, core.ErrNotAvailable
		}
		input := c.input
		if input == nil || c.inputClaimed || offset != 0 {
			if input != nil {
				input.release(s)
				c.input = nil
			}
			var err error
			input, err = s.openCatchUpInput(ctx, ss, c.info, offset, c.preferredInput, false)
			if err != nil {
				return core.ArchiveRangeInput{}, err
			}
			s.enableCatchUpPlayback(input)
			c.input = input
			c.preferredInput = input.stage.inputSource.ID
		}
		c.inputClaimed = true
		return core.ArchiveRangeInput{URL: input.url, Trim: input.trim, Release: func() {
			c.inputMu.Lock()
			defer c.inputMu.Unlock()
			if c.input == input {
				input.release(s)
				c.input = nil
			}
		}}, nil
	}
}

func (s *Service) catchUpSourceError(ctx context.Context, source string, err error) error {
	if errors.Is(err, ErrProviderBusy) {
		return s.wrapProviderConnectionCap(ctx, source, err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return archiveUnavailable()
}

func (c *catchUpSession) close(s *Service) {
	if c == nil {
		return
	}
	for _, previous := range c.previous {
		previous.closeRange(s)
	}
	c.closeRange(s)
}

func (c *catchUpSession) releaseInput(s *Service) {
	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	c.inputClosed = true
	c.releaseInputLocked(s)
}

func (c *catchUpSession) releaseInputLocked(s *Service) {
	if c.input != nil {
		c.input.release(s)
		c.input = nil
	}
}

func (c *catchUpSession) closeRange(s *Service) {
	c.releaseInput(s)
	if c.hls != nil {
		c.hls.Close()
	}
}

// SeekCatchUp returns the current output when the target segment is buffered.
// A seek outside it opens the provider at the requested programme offset.
func (s *Service) SeekCatchUp(ctx context.Context, u *core.User, id string, offset time.Duration) (CatchUpInfo, error) {
	ss, err := s.getSession(ctx, id, u)
	if err != nil {
		return CatchUpInfo{}, err
	}
	ss.prepareMu.Lock()
	defer ss.prepareMu.Unlock()
	ss.mu.Lock()
	current := ss.catchUp
	if ss.closed || current == nil {
		ss.mu.Unlock()
		return CatchUpInfo{}, core.ErrNotFound
	}
	info := current.info
	if info.StartOver {
		info.End = minTime(s.clockNow(), info.ProgrammeEnd)
	}
	if offset < 0 || offset > info.End.Sub(info.Start) {
		ss.mu.Unlock()
		return CatchUpInfo{}, ErrInvalidCatchUpRange
	}
	if offset == info.End.Sub(info.Start) {
		if len(current.previous) > 0 {
			info.Origin = current.previous[0].info.Origin
			info.MediaGeneration = current.previous[0].info.MediaGeneration
		}
		ss.mu.Unlock()
		return info, nil
	}
	for _, chunk := range append(append([]*catchUpSession(nil), current.previous...), current) {
		buffer, ok := chunk.hls.(interface{ HasBufferedPosition(time.Duration) bool })
		if ok && offset >= chunk.info.Origin && offset < chunk.info.End.Sub(info.Start) && buffer.HasBufferedPosition(offset-chunk.info.Origin) {
			if len(current.previous) > 0 {
				info.Origin = current.previous[0].info.Origin
				info.MediaGeneration = current.previous[0].info.MediaGeneration
			}
			ss.mu.Unlock()
			return info, nil
		}
	}
	ss.mu.Unlock()
	// Release the current provider connection before opening a new range;
	// even single-connection providers must support seeking.
	current.inputMu.Lock()
	current.inputPaused = true
	current.releaseInputLocked(s)
	current.inputMu.Unlock()
	info.Origin = offset
	next, err := s.openCatchUp(ctx, ss, info)
	if err != nil {
		// Keep the old playlist usable if the new range could not open.
		// A concurrent Stop still prevents reopening through inputClosed.
		current.inputMu.Lock()
		current.inputPaused = false
		current.inputMu.Unlock()
		return CatchUpInfo{}, err
	}
	ss.mu.Lock()
	if ss.closed {
		ss.mu.Unlock()
		next.close(s)
		return CatchUpInfo{}, core.ErrNotFound
	}
	ss.catchUp = next
	ss.mu.Unlock()
	current.close(s)
	return next.info, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (s *Service) serveCatchUp(w http.ResponseWriter, r *http.Request, ss *session, archive *catchUpSession, n *int) {
	if n == nil {
		first := archive
		if len(archive.previous) > 0 {
			first = archive.previous[0]
		}
		if generation := r.URL.Query().Get("archive"); generation != "" && generation != first.info.MediaGeneration {
			http.NotFound(w, r)
			return
		}
		if archive.info.StartOver {
			s.extendStartOver(ss, archive)
			s.serveStartOverPlaylist(w, r, archive)
			return
		}
		archive.hls.ServePlaylist(w, r)
		return
	}
	for _, previous := range archive.previous {
		if strings.HasPrefix(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], "g-"+previous.info.MediaGeneration+"-") {
			archive = previous
			break
		}
	}
	ss.mu.Lock()
	ss.consumed, ss.mediaStarted, ss.last = true, true, s.clockNow()
	ss.mu.Unlock()
	s.activeCatchUpRead(w, r, ss, archive, *n)
}

// Extend only as the player reloads its playlist and the current range has
// finished producing. A single provider connection works even at boundaries.
func (s *Service) extendStartOver(ss *session, archive *catchUpSession) {
	if !ss.prepareMu.TryLock() {
		return
	}
	ss.mu.Lock()
	current := ss.catchUp
	closed := ss.closed
	ss.mu.Unlock()
	if closed || current != archive {
		ss.prepareMu.Unlock()
		return
	}
	now := s.clockNow()
	end := minTime(now.Truncate(10*time.Second), archive.info.ProgrammeEnd)
	if !now.Before(archive.info.ProgrammeEnd) {
		end = archive.info.ProgrammeEnd
	}
	complete, ok := archive.hls.(interface{ ArchiveRangeComplete() bool })
	if !end.After(archive.info.End) || now.Before(archive.retryAt) || !ok || !complete.ArchiveRangeComplete() {
		ss.prepareMu.Unlock()
		return
	}
	go func() {
		defer ss.prepareMu.Unlock()
		archive.releaseInput(s)
		info := archive.info
		info.Origin = info.End.Sub(info.Start)
		info.End = end
		next, err := s.openCatchUp(ss.ctx, ss, info)
		if err != nil {
			archive.retryAt = now.Add(30 * time.Second)
			return
		}
		next.previous = append(append([]*catchUpSession(nil), archive.previous...), archive)
		ss.mu.Lock()
		if ss.closed {
			ss.mu.Unlock()
			next.closeRange(s)
			return
		}
		ss.catchUp = next
		ss.mu.Unlock()
	}()
}

func (s *Service) serveStartOverPlaylist(w http.ResponseWriter, r *http.Request, archive *catchUpSession) {
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		return
	}
	var content strings.Builder
	target := 1
	complete := false
	chunks := append(append([]*catchUpSession(nil), archive.previous...), archive)
	for n, chunk := range chunks {
		chunk.touchOutput()
		playlist := httptest.NewRecorder()
		if growing, ok := chunk.hls.(interface {
			ServeArchiveEventPlaylist(http.ResponseWriter, *http.Request)
		}); ok {
			growing.ServeArchiveEventPlaylist(playlist, r)
		} else {
			chunk.hls.ServePlaylist(playlist, r)
		}
		if playlist.Code != http.StatusOK {
			http.Error(w, "Archive output unavailable", http.StatusBadGateway)
			return
		}
		if n > 0 {
			content.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		complete = strings.HasSuffix(playlist.Body.String(), "#EXT-X-ENDLIST\n")
		for _, line := range strings.Split(playlist.Body.String(), "\n") {
			if value, ok := strings.CutPrefix(line, "#EXT-X-TARGETDURATION:"); ok {
				duration, _ := strconv.Atoi(value)
				target = max(target, duration)
			}
			if strings.HasPrefix(line, "#EXTINF:") || strings.HasPrefix(line, "#EXT-X-MAP:") || strings.HasPrefix(line, "#EXT-X-DISCONTINUITY") || line != "" && !strings.HasPrefix(line, "#") {
				content.WriteString(line + "\n")
			}
		}
	}
	fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-START:TIME-OFFSET=0,PRECISE=YES\n", target)
	_, _ = w.Write([]byte(content.String()))
	if complete && !archive.info.End.Before(archive.info.ProgrammeEnd) {
		_, _ = w.Write([]byte("#EXT-X-ENDLIST\n"))
	}
}

func (s *Service) activeCatchUpRead(w http.ResponseWriter, r *http.Request, ss *session, archive *catchUpSession, n int) {
	ss.activeReads.Add(1)
	defer ss.activeReads.Add(-1)
	observed := s.observeContinuousMedia(w, ss)
	defer observed.done()
	archive.hls.ServeSegment(observed, r, n)
}

// TouchLiveSession renews an authorized playback lease without moving its position.
func (s *Service) TouchLiveSession(ctx context.Context, u *core.User, id string) error {
	ss, err := s.getSession(ctx, id, u)
	if err != nil {
		return err
	}
	ss.mu.Lock()
	archive := ss.catchUp
	var observed *core.VelaLivePlayback
	if !ss.closed {
		if s.acceptVelaLivePlayback(ctx, ss) {
			observed = ss.velaLive
		}
		ss.lastControl = s.clockNow()
		if report := core.LiveAudioShaping(ctx); report != nil && (ss.audioShaping == nil || report.Sequence > ss.audioShaping.Sequence) {
			ss.audioShaping = report
			ss.observedAudioEffects |= report.State.Effects()
		}
		if archive != nil {
			ss.last = ss.lastControl
		}
	}
	ss.mu.Unlock()
	if observed != nil {
		if registry, ok := s.o.Playback.(interface{ RefreshLiveActivity(context.Context) }); ok {
			registry.RefreshLiveActivity(ctx)
		}
		if observed.SessionID != "" {
			s.emitDirectVelaPlayback(ctx, ss, "SessionUpdated", observed)
		}
	}
	if archive != nil {
		archive.touchOutput()
		for _, prior := range archive.previous {
			prior.touchOutput()
		}
	}
	return nil
}

func (c *catchUpSession) touchOutput() {
	if keep, ok := c.hls.(interface{ Touch() }); ok {
		keep.Touch()
	}
}

// ServeCatchUpTS streams the finite MPEG-TS rendition to Xtream clients.
func (s *Service) ServeCatchUpTS(w http.ResponseWriter, r *http.Request, id string, u *core.User) {
	ss, err := s.getSession(r.Context(), id, u)
	if err != nil {
		writeStreamError(w, err)
		return
	}
	ss.mu.Lock()
	archive := ss.catchUp
	ss.mu.Unlock()
	if archive == nil || archive.info.Decision.Container != transcode.ContainerMPEGTS {
		writeStreamError(w, core.ErrNotAvailable)
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "video/mp2t")
		return
	}

	ss.activeReads.Add(1)
	defer ss.activeReads.Add(-1)
	ss.mu.Lock()
	ss.consumed = true
	ss.last = s.clockNow()
	ss.mu.Unlock()

	playlist := httptest.NewRecorder()
	archive.hls.ServePlaylist(playlist, r)
	body := strings.TrimSpace(playlist.Body.String())
	if playlist.Code != http.StatusOK || !strings.HasSuffix(body, "\n#EXT-X-ENDLIST") {
		writeStreamError(w, core.ErrNotAvailable)
		return
	}

	observed := s.observeContinuousMedia(w, ss)
	defer observed.done()
	fail := func() {
		if observed.status != 0 {
			// Reset the stream so a partial body cannot look complete.
			panic(http.ErrAbortHandler)
		}
		writeStreamError(w, core.ErrNotAvailable)
	}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		n, ok := transcode.ParseSegmentName(line)
		if !ok || n < 0 || r.Context().Err() != nil {
			fail()
			return
		}
		part := r.Clone(r.Context())
		part.URL.Path = "/" + line
		part.Header.Del("Range")
		output := http.ResponseWriter(observed)
		var first *httptest.ResponseRecorder
		if observed.status == 0 {
			// Validate the opening segment before committing the response.
			first = httptest.NewRecorder()
			output = first
		}
		writer := &archiveTSWriter{output: output, header: make(http.Header)}
		archive.hls.ServeSegment(writer, part, n)
		if !writer.complete() || r.Context().Err() != nil {
			fail()
			return
		}
		if first != nil {
			w.Header().Set("Content-Type", "video/mp2t")
			if n, err := observed.Write(first.Body.Bytes()); err != nil || n != first.Body.Len() {
				fail()
				return
			}
		}
		if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			fail()
			return
		}
	}
	if observed.bytes == 0 {
		fail()
	}
}

// Each segment supplies its own HTTP headers. Only the bytes belong in the
// continuous response.
type archiveTSWriter struct {
	output http.ResponseWriter
	header http.Header
	status int
	bytes  int64
	failed bool
}

func (w *archiveTSWriter) Header() http.Header { return w.header }
func (w *archiveTSWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *archiveTSWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	if w.status != http.StatusOK || len(p) == 0 {
		return len(p), nil
	}
	n, err := w.output.Write(p)
	w.bytes += int64(n)
	w.failed = w.failed || err != nil || n != len(p)
	return n, err
}

func (w *archiveTSWriter) complete() bool {
	if w.status != http.StatusOK || w.failed || w.bytes == 0 {
		return false
	}
	if size := w.header.Get("Content-Length"); size != "" {
		expected, err := strconv.ParseInt(size, 10, 64)
		return err == nil && w.bytes == expected
	}
	return true
}
