package livetv

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/onair"
	"github.com/braedonsaunders/ether/internal/onair/raster"
	"github.com/braedonsaunders/ether/internal/onair/signal"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type liveMomentSource interface {
	LiveRenderAllowed(r core.ClipRequest) (allowed bool, speedX float64, reason string)
	OpenMoment(ctx context.Context, r core.ClipRequest, width, height, fpsNum, fpsDen int, loop bool, openClip func(ctx context.Context, path string, loop bool) (onair.FrameReader, error)) (*onair.MomentStream, string, error)
	CachedStandby(ctx context.Context, lookID string) (core.ClipRef, bool)
	StandbyMoment(lookID string) (string, bool)
}

type decoderFrameReader struct {
	mu      sync.Mutex
	callCtx context.Context
	dec     transcode.Decoder
}

func (r *decoderFrameReader) setCallCtx(ctx context.Context) {
	r.mu.Lock()
	r.callCtx = ctx
	r.mu.Unlock()
}

func (r *decoderFrameReader) ReadFrame(video []byte) ([]byte, error) {
	r.mu.Lock()
	ctx := r.callCtx
	r.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	f, err := r.dec.Next(ctx)
	if err != nil {
		return nil, err
	}
	copy(video, f.Video)
	f.ReleaseVideo()
	return f.PCM, nil
}

func (r *decoderFrameReader) Close() error {
	return r.dec.Close()
}

type momentStreamDecoder struct {
	s             *Service
	channelID     string
	moment        string
	mode          string
	coldPlate     bool
	stream        *onair.MomentStream
	baseReader    *decoderFrameReader
	format        transcode.RawFormat
	chromaScratch []byte
}

func (d *momentStreamDecoder) startupBurstReady() bool {
	return !d.coldPlate || d.stream.AnimationReady()
}

func (d *momentStreamDecoder) Next(ctx context.Context) (transcode.RawFrame, error) {
	if err := ctx.Err(); err != nil {
		return transcode.RawFrame{}, err
	}
	if d.baseReader != nil {
		d.baseReader.setCallCtx(ctx)
	}
	video := make([]byte, d.format.Width*d.format.Height*3/2)
	audio, err := d.stream.ReadFrame(video)
	if err != nil {
		if errors.Is(err, onair.ErrLiveBelowRealtime) && d.s != nil {
			d.s.noteMomentPlayout(d.channelID, d.moment, "fallback", d.stream.SpeedX(), err.Error())
		}
		return transcode.RawFrame{}, err
	}
	if d.format.PixelFormat == "nv12" {
		i420ToNV12InPlace(video, d.format.Width, d.format.Height, &d.chromaScratch)
	}
	transition := false
	if mode := d.stream.Mode(); mode != d.mode {
		transition = mode == "cached" || mode == "split-cached"
		d.mode = mode
		if d.s != nil {
			d.s.noteMomentPlayout(d.channelID, d.moment, mode, d.stream.SpeedX(), "")
		}
	}
	return transcode.RawFrame{Video: video, PCM: audio, GraphicsTransition: transition}, nil
}

func (d *momentStreamDecoder) Close() error {
	err := d.stream.Close()
	if d.s != nil && d.stream.SpeedX() > 0 {
		d.s.noteMomentSpeed(d.stream.SpeedX())
	}
	return err
}

func (s *Service) screenDefaults(c Channel) config.LiveTVScreens {
	defaults := config.LiveTVScreens{NoSignal: "error", OffAir: "card", ApplyTo: "converted"}
	if c.Kind == "iptv" {
		// IPTV plays through a continuous output; its visible failure mode is
		// the warm reconnecting screen.
		defaults.NoSignal, defaults.ApplyTo = "card", "all"
	}
	if c.Look != nil && c.Look.LookID != "" {
		// Match StyleScreensEditor when the style has no explicit override.
		defaults.NoSignal, defaults.StationID = "card", true
		if s.o.StyleScreens != nil {
			if v := s.o.StyleScreens(c.Look.LookID); v != nil {
				defaults = *v
			}
		}
	}
	return defaults
}
func (s *Service) screenStyle(c Channel, offair bool) string {
	defaults := s.screenDefaults(c)
	style := defaults.NoSignal
	if offair {
		style = defaults.OffAir
	}
	if c.Screens != nil {
		override := c.Screens.NoSignal
		if offair {
			override = c.Screens.OffAir
		}
		if override != "" {
			style = override
		}
	}
	if style == "" {
		if offair {
			return "card"
		}
		return "error"
	}
	return style
}

// useBroadcast reports the channels that play through a continuous output.
// IPTV defaults to it (Steady); the tune itself may still refuse a 4K or HDR
// source, or a host without encode capacity, and take a direct path. A channel
// whose owner chose no screen at all ("error") never shows one, so it plays
// direct.
// preferSteadyAtTune reports whether a channel should start directly on the
// Steady decode/re-encode pipeline instead of trying direct copy/remux first.
// Standard IPTV channels copy or remux by default and only escalate to Steady
// when the viewer cannot decode the source video, the owner opts in (force
// transcode, rock-solid reserve, or station look), a shared Steady broadcast
// is already active, or the channel's preferred source has proven flaky.
func (s *Service) preferSteadyAtTune(c Channel, key broadcastKey) bool {
	if c.Kind != "iptv" {
		return true
	}
	if c.Transcode || s.stabilityPreset(c) == stabilityRockSolid || (c.Look != nil && c.Look.LookID != "") {
		return true
	}
	if s.broadcasts.running(key) != nil {
		return true
	}
	if candidates := s.orderedSourceCandidates(c); len(candidates) > 0 {
		// Only the leading candidate decides the initial delivery mode.
		src := candidates[0]
		if history, ok := s.sourceHistory(c.ID, src); ok {
			if facts := history.TuneFacts; facts != nil && s.o.Now().Sub(facts.At) < tuneFactsLifetime {
				code, _ := steadyRefusal(&facts.Info)
				if code == steadyRefusedUHD || code == steadyRefusedHDR {
					// The Direct tune verifies the current stream. Avoid a
					// separate Steady admission probe for a feed that Steady
					// could not serve when last measured.
					return false
				}
			}
		}
		return s.steadyClass(c, src) == steadyClassFlaky
	}
	return false
}

func (s *Service) useBroadcast(c Channel) bool {
	if c.Kind == "virtual" {
		return true
	}
	return c.Kind == "iptv" && (c.Screens == nil || c.Screens.NoSignal != "error")
}

// coldFallbackAllowed distinguishes an owner-selected outage screen from the
// default reconnecting screen used after a provider has already aired.
func (s *Service) coldFallbackAllowed(c Channel) bool {
	if !s.useBroadcast(c) || s.screenStyle(c, false) == "error" {
		return false
	}
	return c.Kind == "virtual" || (c.Screens != nil && c.Screens.NoSignal != "") || (c.Look != nil && c.Look.LookID != "")
}

func (s *Service) screenRequest(c Channel, reason string) core.ClipRequest {
	offair := reason == offAirSlate
	style := s.screenStyle(c, offair)
	generic := "0"
	if style == "error" {
		style = "card"
		generic = "1"
	}
	if reason != offAirSlate && reason != "busy" {
		reason = "reconnecting"
	}
	station := "0"
	stationID := s.screenDefaults(c).StationID
	id := ""
	if c.Look != nil && c.Look.LookID != "" {
		id = c.Look.LookID
	}
	if id != "" && s.o.StyleScreens != nil {
		if v := s.o.StyleScreens(id); v != nil {
			stationID = v.StationID
		}
	}
	if stationID {
		station = "1"
	}
	lookID := id
	if c.Look != nil && c.Look.LookID != "" {
		lookID = c.Look.LookID
	}
	return core.ClipRequest{LookID: lookID, Moment: "screen." + style, ChannelID: c.ID, Bind: map[string]string{"screen.reason": reason, "screen.back": "", "channel.name": c.Name, "channel.number": c.Number, "screen.stationId": station, "screen.generic": generic}}
}
func (s *Service) openGraphicsDecoder(ctx context.Context, runner transcode.ContinuousRunner, request core.ClipRequest, format transcode.RawFormat, loop bool) (transcode.Decoder, func(), error) {
	if s.o.Graphics == nil {
		return nil, nil, core.ErrNotAvailable
	}
	// A static scene owns a live phosphor engine, never a looping cached clip.
	if source, ok := s.o.Graphics.(overlaySource); ok {
		if doc, bindings, found := source.Overlay(ctx, request); found {
			if foreground, live := doc.StaticForeground(); live {
				overlay := compactOverlay(raster.Render(foreground, bindings, doc.Poster, format.Width, format.Height), format)
				seed := int64Hash(request.ChannelID + request.LookID)
				return newSignalInputDecoder(signal.NewStatic(format.Width, format.Height, seed), overlay, format, s.o.Now(), true, seed), nil, nil
			}
		}
	}
	if lm, ok := s.o.Graphics.(liveMomentSource); ok {
		clipFormat := format
		clipFormat.PixelFormat = "yuv420p"
		stream, mode, err := lm.OpenMoment(ctx, request, format.Width, format.Height, format.FPSNum, format.FPSDen, loop, func(cctx context.Context, path string, clipLoop bool) (onair.FrameReader, error) {
			dec, dErr := runner.StartDecoder(cctx, transcode.DecoderRequest{
				SessionID: "graphics-" + filepath.Base(path),
				InputURL:  path,
				Format:    clipFormat,
				Loop:      clipLoop,
			})
			if dErr != nil {
				return nil, dErr
			}
			return &decoderFrameReader{callCtx: cctx, dec: dec}, nil
		})
		if err != nil {
			if errors.Is(err, onair.ErrLiveBelowRealtime) {
				s.noteMomentPlayout(request.ChannelID, request.Moment, "fallback", 0, mode)
			}
			return nil, nil, err
		}
		s.noteMomentPlayout(request.ChannelID, request.Moment, mode, stream.SpeedX(), "")
		return &momentStreamDecoder{
			s:         s,
			channelID: request.ChannelID,
			moment:    request.Moment,
			mode:      mode,
			coldPlate: mode == "static-plate",
			stream:    stream,
			format:    format,
		}, nil, nil
	}
	clip, ok := s.o.Graphics.Clip(ctx, request)
	if !ok {
		s.o.Graphics.Ensure(ctx, request)
		return nil, nil, core.ErrNotAvailable
	}
	decoder, err := runner.StartDecoder(ctx, transcode.DecoderRequest{SessionID: "graphics-" + clip.Hash, InputURL: clip.Path, Format: format, Loop: loop})
	return decoder, nil, err
}

func (p *scheduleBroadcastPlanner) standbyPlan() (broadcastPlan, bool) {
	c := p.channel
	if c.Look == nil || c.Look.LookID == "" || p.s == nil || p.s.o.Graphics == nil {
		return broadcastPlan{}, false
	}
	lm, ok := p.s.o.Graphics.(liveMomentSource)
	if !ok {
		return broadcastPlan{}, false
	}
	clip, ok := p.cachedStandby(lm, c.Look.LookID)
	if !ok || clip.Path == "" {
		return broadcastPlan{}, false
	}
	return broadcastPlan{
		id:      "standby-" + c.ID + "-" + clip.Hash,
		element: "standby",
		open: func(ctx context.Context) (transcode.Decoder, func(), error) {
			d, err := p.runner.StartDecoder(ctx, transcode.DecoderRequest{
				SessionID: "standby-" + clip.Hash,
				InputURL:  clip.Path,
				Format:    p.format,
				Loop:      true,
			})
			return d, nil, err
		},
	}, true
}

// cachedStandby answers the look's standby clip from a short memo: a hit
// stays valid for 30 s, a miss is retried after 5 s so a newly rendered
// standby is picked up quickly.
func (p *scheduleBroadcastPlanner) cachedStandby(lm liveMomentSource, lookID string) (core.ClipRef, bool) {
	now := time.Now()
	p.standbyMu.Lock()
	if p.standbyLook == lookID && !p.standbyAt.IsZero() {
		ttl := 5 * time.Second
		if p.standbyOK {
			ttl = 30 * time.Second
		}
		if now.Sub(p.standbyAt) < ttl {
			ref, ok := p.standbyRef, p.standbyOK
			p.standbyMu.Unlock()
			return ref, ok
		}
	}
	p.standbyMu.Unlock()
	ref, ok := lm.CachedStandby(context.Background(), lookID)
	p.standbyMu.Lock()
	p.standbyLook, p.standbyRef, p.standbyOK, p.standbyAt = lookID, ref, ok, now
	p.standbyMu.Unlock()
	return ref, ok
}

func (p *scheduleBroadcastPlanner) screen(time.Time) broadcastPlan {
	if standby, ok := p.standbyPlan(); ok {
		standby.id = "screen-" + standby.id
		return standby
	}
	return p.s.screenPlan(p.channel, p.runner, p.format)
}

// Keep the current title ready independently of provider outage screens.
// Standby masters contain background only; they cannot air as opening cards.
func (p *scheduleBroadcastPlanner) momentRequestAt(now time.Time) (core.ClipRequest, string) {
	c := p.s.graphicsChannel(p.channel)
	p.mu.Lock()
	defer p.mu.Unlock()
	selected := Programme{Item: Item{Slate: "ident"}}
	for _, programme := range p.window {
		if now.Before(programme.Start) || !now.Before(programme.End) {
			continue
		}
		selected = programme
		if len(p.shortAirings) > 0 {
			if tail, ok := p.shortAirings[broadcastProgrammeID(programme)]; ok && !now.Before(tail.start) {
				selected = tail.programme()
				break
			}
		}
		if programme.Item.Key != 0 {
			// Joining mid-programme needs a title for that programme, rather than
			// a station ident or the title of an unrelated future airing.
			selected.Item = Item{Slate: "ident"}
			if tonightEnabledAt(c, now) {
				selected.Item.Slate = "tonight"
			} else if c.Look != nil && c.Look.UpNext {
				selected.Item.Slate = "upnext"
			}
			selected.Start = now
			selected.End = programme.Start // include the current title in clip bindings
		}
		break
	}
	return p.s.clipRequest(c, selected, p.window), selected.ID
}

func (p *scheduleBroadcastPlanner) momentScreenAt(now time.Time) broadcastPlan {
	// Without a graphics source there is no opening title to hold. Use the
	// configured, prewarmed signal screen while the programme opens.
	if p.s.o.Graphics == nil {
		return broadcastPlan{}
	}
	c := p.channel
	request, id := p.momentRequestAt(now)
	return broadcastPlan{id: "moment-card-" + c.ID + "-" + id + "-" + request.Moment, element: request.Moment, open: func(ctx context.Context) (transcode.Decoder, func(), error) {
		if p.s.o.Graphics == nil || c.Look == nil {
			request.Bind["screen.reason"] = "moment"
			return p.s.openSignalDecoder(ctx, request, p.format)
		}
		decoder, release, err := p.s.openGraphicsDecoder(ctx, p.runner, request, p.format, true)
		if title, ok := decoder.(*momentStreamDecoder); ok {
			title.stream.UseExternalSegmentClock()
			title.stream.StartCompleteTitle()
		}
		return decoder, release, err
	}}
}
func (p *providerBroadcastPlanner) screen(time.Time) broadcastPlan {
	return p.s.screenPlan(p.channel, p.runner, p.format)
}
func (s *Service) screenPlan(c Channel, runner transcode.ContinuousRunner, format transcode.RawFormat) broadcastPlan {
	return s.signalPlan(c, "reconnecting", "", format)
}

var (
	// errUHDStart marks a tune that was starting a new 4K output.
	errUHDStart = errors.New("live TV: 4K channel did not start")
	// errUHDEncoder marks a 4K encoder this server could not run.
	errUHDEncoder = errors.New("live TV: 4K encoder did not start")
)

func (s *Service) startBroadcast(ctx context.Context, ss *session) error {
	return s.startBroadcastWithRelaySeed(ctx, ss, nil)
}

func (s *Service) startBroadcastWithRelaySeed(ctx context.Context, ss *session, relaySeed **steadyLink) error {
	if err := ss.live(ctx); err != nil {
		return err
	}
	started := time.Now()
	failed, err := s.startBroadcastAttempt(ctx, ss, nil, relaySeed)
	if errors.Is(err, errUHDStart) && ss.live(ctx) == nil {
		// Whatever went wrong with 4K, this tune still gets its channel. Only an
		// encoder that does not run says anything about the next one.
		encoder := errors.Is(err, errUHDEncoder)
		if encoder {
			s.noteUHDFailure(started)
		}
		s.sessionLog(ss).Warn("4K channel could not start; using 1080p", "reason", err, "encoder", encoder)
		ss.mu.Lock()
		ss.noUHD = true
		ss.mu.Unlock()
		failed, err = s.startBroadcastAttempt(ctx, ss, nil, relaySeed)
	}
	if failed != nil && ss.live(ctx) == nil {
		s.sessionLog(ss).Info("live broadcast retrying cold", "reason", err)
		_, err = s.startBroadcastAttempt(ctx, ss, failed, relaySeed)
	}
	return err
}

func (s *Service) startBroadcastAttempt(ctx context.Context, ss *session, failed *broadcast, relaySeed **steadyLink) (_ *broadcast, startErr error) {
	ss.mu.Lock()
	c, user, caps, refused := ss.info.Channel, ss.user, ss.caps, ss.steadyRefused
	initialTune, copyFirst := !ss.ready, ss.copyFirst
	ss.mu.Unlock()
	if copyFirst {
		return nil, fmt.Errorf("%w: copy-first playback", errSteadyRefused)
	}
	if !s.o.OperatorPolicy.Allows(operatorpolicy.VideoEncode) {
		if c.Kind == "iptv" {
			return nil, fmt.Errorf("%w: %w", errSteadyRefused, core.ErrVideoTranscodingDisabled)
		}
		return nil, core.ErrVideoTranscodingDisabled
	}
	runner, ok := s.transcoder().(transcode.ContinuousRunner)
	if !ok {
		if c.Kind == "iptv" && refused == "" {
			ss.mu.Lock()
			ss.steadyRefused = steadyRefusedNoTranscoder
			ss.mu.Unlock()
			return nil, fmt.Errorf("%w: no continuous transcoder", errSteadyRefused)
		}
		return nil, core.ErrNotAvailable
	}
	key := broadcastKey{channelID: c.ID}
	if c.Personal != nil {
		key.viewerID = user.ID
	}
	// A failed shared output may still have viewers. Leave their leases
	// attached and start this tune on a separate output if it is still registered.
	if failed != nil && s.broadcasts.running(key) == failed {
		key.recoveryID = ss.info.ID
	}
	var format transcode.RawFormat
	var outputHeight, bitrate int
	var admitted *steadyAdmission
	var picture libraryPicture
	started := func() {}
	defer func() { started() }()
	var baseHeight, baseBitrate int
	if c.Kind == "iptv" {
		if refused != "" {
			// A direct tune that Steady already refused never escalates back.
			return nil, fmt.Errorf("%w: %s", errSteadyRefused, refused)
		}
		full := 0
		if running := s.broadcasts.running(key); running != nil {
			format, full = running.format, running.steadyBitrate
		} else if !s.preferSteadyAtTune(c, key) {
			s.sessionLog(ss).Debug("live steady deferred", "reason", steadyRefusedCopy)
			ss.mu.Lock()
			ss.steadyRefused = steadyRefusedCopy
			ss.mu.Unlock()
			return nil, fmt.Errorf("%w: direct copy preferred", errSteadyRefused)
		} else {
			var code, detail string
			var admissionErr error
			ss.mu.Lock()
			direct := ss.direct
			inputURL := ss.inputURL
			ss.mu.Unlock()
			admitted, code, detail, admissionErr = s.admitSteadySeed(ctx, c, direct, ss.cachedMasterFor(inputURL), relaySeed)
			if admissionErr != nil {
				return nil, admissionErr
			}
			if code != "" {
				s.sessionLog(ss).Info("live playback path selected", "path", "direct", "reason", code, "detail", detail)
				ss.mu.Lock()
				ss.steadyRefused = code
				ss.mu.Unlock()
				return nil, fmt.Errorf("%w: %s", errSteadyRefused, detail)
			}
			format, full = admitted.shape.format, admitted.shape.bitrateKbps
		}
		outputHeight, bitrate = steadyRendition(format, full, caps)
	} else {
		started = sync.OnceFunc(s.lockLibraryStart(key))
		ss.mu.Lock()
		noUHD := ss.noUHD
		ss.mu.Unlock()
		uhd := !noUHD && s.playsUHDChannel(caps)
		if uhd && caps.GuidePreview && s.broadcasts.running(key) == nil && !s.encodersToSpare() {
			// Browsing the guide never takes the last encoder for 4K.
			s.sessionLog(ss).Info("library channel starts below 4K", "reason", "a guide preview would take the last encoder")
			uhd = false
		}
		picture, format = s.libraryPictureFor(key, uhd)
		if picture.height > 1080 && picture.grant != nil {
			defer func() {
				if startErr != nil && ctx.Err() == nil {
					startErr = fmt.Errorf("%w: %w", errUHDStart, startErr)
				}
			}()
		}
		if picture.height > 1080 && !uhd {
			caps.MaxHeight = min(cmp.Or(caps.MaxHeight, 1080), 1080) // shares a smaller picture
		}
		step := picture.ladder().step(caps)
		outputHeight, bitrate = step.height, step.kbps
		base := picture.baseline().ladder().step(caps)
		baseHeight, baseBitrate = base.height, base.kbps
	}
	var attrs []any
	if admitted != nil {
		attrs = []any{"allocation", admitted.class}
		if admitted.link != nil {
			attrs = append(attrs, "source_open_elapsed", admitted.sourceOpenElapsed,
				"probe_elapsed", admitted.probeElapsed, "first_picture_elapsed", admitted.pictureElapsed)
		}
	}
	startCtx := ctx
	if c.Kind == "iptv" {
		budget := iptvStartFloor
		if admitted != nil && admitted.startBudget > 0 {
			budget = admitted.startBudget
		}
		if core.LiveHandover(ctx) {
			if running := s.broadcasts.running(key); running != nil {
				budget = max(budget, 3*running.segment+3*time.Second)
			}
		}
		var cancel context.CancelFunc
		startCtx, cancel = context.WithTimeout(ctx, budget)
		defer cancel()
	}
	launch := broadcastLaunch{channel: c, user: user, caps: caps, key: key, runner: runner, format: format, outputHeight: outputHeight, bitrate: bitrate, admitted: admitted, picture: picture, logAttrs: attrs}
	lease, info, err := s.launchBroadcast(startCtx, ss, launch)
	if errors.Is(err, transcode.ErrTooManyTranscodes) && baseBitrate > 0 && (outputHeight != baseHeight || bitrate != baseBitrate) && outputHeight <= 1080 && s.broadcasts.running(key) == nil {
		// A 4K start that finds no encoder is tried again by the caller at 1080p.
		// The channel could not start with its better picture. Start the ordinary one.
		launch.outputHeight, launch.bitrate = baseHeight, baseBitrate
		// The first attempt returned its reservation with its output.
		launch.picture = picture.baseline()
		launch.format = s.libraryFormat(launch.picture)
		lease, info, err = s.launchBroadcast(startCtx, ss, launch)
	}
	started()
	if err != nil {
		return nil, err
	}
	// Browsing past a 4K channel must not leave its encoder running.
	if caps.GuidePreview && picture.height > 1080 {
		lease.discardWhenUnused = true
	}
	attached, keepWarm := false, false
	defer func() {
		if !attached {
			lease.close()
			if !keepWarm || ctx.Err() != nil {
				s.broadcasts.discardCold(lease.broadcast)
			}
		}
	}()
	deferOpening := c.Kind == "virtual" && initialTune && caps.DeferLivePlaylist && !core.LiveHandover(ctx) && !lease.joined && !browserRelayStartup(caps)
	if !deferOpening {
		if err := s.awaitBroadcastStart(startCtx, ss, lease, c, caps); err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, ctx.Err()
			}
			if c.Kind == "virtual" && initialTune && caps.GuidePreview && errors.Is(err, errBroadcastFirstMediaPending) && !lease.joined {
				// A slow 4K start ends with this request instead.
				// Let the guide show its pending state while the existing
				// broadcast keeps preparing. Its normal idle deadline
				// releases the output if the viewer leaves instead.
				keepWarm = !lease.discardWhenUnused
				return nil, core.ErrPrepareSlow
			}
			if c.Kind == "virtual" && errors.Is(err, core.ErrNotAvailable) {
				err = &TuneError{Code: "programme_could_not_start", Stage: "broadcast_start", cause: err}
			}
			if lease.joined && !errors.Is(err, context.Canceled) {
				return lease.broadcast, err
			}
			return nil, err
		}
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.closed || ss.ctx != nil && ss.ctx.Err() != nil {
		return nil, core.ErrNotFound
	}
	if _, err := lease.renditionOutput(false); err != nil {
		if lease.joined {
			return lease.broadcast, err
		}
		return nil, err
	}
	ss.broadcast = lease
	ss.broadcastOpeningUntil = time.Time{}
	if deferOpening {
		ss.broadcastOpeningUntil = time.Now().Add(max(12*time.Second, 4*broadcastSegment(lease)))
	}
	ss.info.MediaInfo = &info
	attached = true
	return nil, nil
}

func (s *Service) awaitBroadcastStart(ctx context.Context, ss *session, lease *broadcastLease, c Channel, caps core.ClientCaps) (resultErr error) {
	defer func() {
		if resultErr == nil || errors.Is(ctx.Err(), context.Canceled) || errors.Is(resultErr, context.Canceled) {
			return
		}
		lease.mu.Lock()
		rendition := lease.attached
		lease.mu.Unlock()
		if rendition == nil {
			return
		}
		if encoder, ok := rendition.encoder.(interface{ OpeningDiagnostic() string }); ok {
			if detail := encoder.OpeningDiagnostic(); detail != "" {
				failure := Diagnose("broadcast_start", resultErr)
				attrs := append(failure.LogAttrs(), "message", failure.Error(), "encoder", detail)
				s.sessionLog(ss).Info("live broadcast opening failed", attrs...)
			}
		}
	}()
	if provider, ok := lease.broadcast.planner.(*providerBroadcastPlanner); ok && !s.coldFallbackAllowed(c) {
		if err := provider.awaitFirstPicture(ctx); err != nil {
			return err
		}
	}
	minSegments := 1
	// A viewer who is already playing lives on what they hold. They need the next
	// piece as soon as there is one, not an opening cushion.
	playing := ss.delivery.started()
	if browserRelayStartup(caps) && !playing {
		minSegments = browserOpeningSegments
	}
	cushionCtx := ctx
	if index, err := lease.renditionOutput(false); err != nil {
		return err
	} else if _, ok := index.Latest(); lease.reusedRendition && ok {
		// An existing rendition should already have an opening window.
		// Give it one cut to recover without spending the cold startup budget.
		// One that is still starting is waited for like the viewer who began it.
		var cancel context.CancelFunc
		cushionCtx, cancel = context.WithTimeout(ctx, broadcastSegment(lease)+time.Second)
		defer cancel()
	}
	if err := awaitBroadcastCushion(cushionCtx, lease, playing || c.Kind == "iptv" || core.LiveApp(ctx) != "", minSegments); err != nil {
		return err
	}
	index, err := lease.renditionOutput(false)
	if err != nil {
		return err
	}
	latest, ok := index.Latest()
	if !ok {
		return core.ErrNotAvailable
	}
	end := latest.Start.Add(latest.Duration)
	ss.mu.Lock()
	user := ss.user
	ss.mu.Unlock()
	ctx, err = s.readBroadcastPolicy(ctx, ss, &user, !lease.reusedRendition)
	if err != nil {
		return err
	}
	segments, err := s.broadcastPlaylistWindow(ctx, ss, index, s.broadcastWindowStart(lease, end), end)
	if err != nil {
		return err
	}
	if len(segments) < minSegments {
		return core.ErrNotAvailable
	}
	if media, ok := index.(interface {
		Playable(segments []transcode.Segment, fmp4, warm bool) bool
	}); ok && !media.Playable(segments, broadcastUsesFMP4(caps), lease.reusedRendition) {
		return core.ErrNotAvailable
	}
	if c.Kind == "iptv" {
		ss.mu.Lock()
		started := ss.tuneStartedAt
		ss.mu.Unlock()
		if !started.IsZero() && ctx.Err() == nil {
			s.sessionLog(ss).Info("live broadcast playlist ready", "elapsed", time.Since(started),
				"segment_duration", segments[0].Duration, "segment_count", len(segments))
		}
	}
	return ctx.Err()
}

// broadcastLaunch is everything a viewer's continuous output needs: the
// working format, the viewer's rendition and, for a new provider output, its
// admitted first input.
type broadcastLaunch struct {
	channel      Channel
	user         core.User
	caps         core.ClientCaps
	key          broadcastKey
	runner       transcode.ContinuousRunner
	format       transcode.RawFormat
	outputHeight int
	bitrate      int
	admitted     *steadyAdmission
	picture      libraryPicture // library channels only
	logAttrs     []any
	late         bool // the viewer is already tuned; do not wait for media within a new limit
}

// launchBroadcast starts (or joins) the output and attaches one rendition
// lease for the viewer. It owns admitted's link: consumed by a new output,
// closed otherwise.
func (s *Service) launchBroadcast(ctx context.Context, ss *session, l broadcastLaunch) (*broadcastLease, core.MediaInfo, error) {
	c, user, caps, key, runner, format, outputHeight, bitrate, admitted := l.channel, l.user, l.caps, l.key, l.runner, l.format, l.outputHeight, l.bitrate, l.admitted
	consumed, granted := false, false
	defer func() {
		if admitted != nil && !consumed {
			admitted.link.close(s)
		}
		if !granted {
			l.picture.grant.Release()
		}
	}()
	rate := float64(format.FPSNum) / float64(format.FPSDen)
	sourceInfo := core.MediaInfo{Container: "mp4", Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "h264", Width: format.Width, Height: format.Height, FrameRate: rate}, {Index: 1, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000}}}
	outputCaps := caps
	outputCaps.VideoCodecs = []string{"h264"}
	outputCaps.AudioCodecs = []string{"aac"}
	outputCaps.MaxHeight = outputHeight
	decision := s.transcoder().Decide(sourceInfo, outputCaps, core.DecideOptions{AudioStream: 1, SubtitleStream: -1, AudioFilters: liveAudioFilters(caps, 2)})
	decision.Kind = core.DecisionTranscode
	decision.VideoCopy = false
	decision.AudioCopy = false
	decision.VideoCodec = pictureCodec(outputHeight)
	decision.AudioCodec = "aac"
	decision.AudioChannels = 2
	decision.AudioSampleRate = 48000
	container := "mpegts"
	if broadcastUsesFMP4(caps) {
		container = transcode.ContainerFMP4
	}
	decision.MaxHeight = outputHeight
	decision.BitrateKbps = bitrate
	decision.Container = container

	info := core.MediaInfo{Container: container, Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: pictureCodec(outputHeight), Profile: pictureProfile(outputHeight), Width: outputHeight * 16 / 9, Height: outputHeight, FrameRate: rate}, {Index: 1, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000}}}
	// Resolve a shared catalogue source as the owner, then enforce every viewer's
	// channel/title policy again at playlist and segment boundaries.
	inputUser := user
	if c.Personal == nil && s.o.InputUser != nil {
		owner, err := s.o.InputUser(ctx)
		if err != nil {
			return nil, core.MediaInfo{}, err
		}
		inputUser = *owner
	}
	renditionID := func(height, kbps int, effects core.AudioEffects) string {
		id := "channel-" + c.ID + "-" + strconv.Itoa(height) + "-" + strconv.Itoa(kbps)
		if effects != 0 {
			id += "-audio-" + strconv.Itoa(int(effects))
		}
		if c.Personal != nil {
			id += "-viewer-" + strconv.FormatInt(user.ID, 10)
		}
		return id
	}
	create := func() (*broadcast, error) {
		var planner broadcastPlanner
		if c.Kind == "virtual" {
			// The source limit follows the baseline, never an upgraded picture.
			_, sourceKbps := baselineFull(l.picture.hardware)
			planner = &scheduleBroadcastPlanner{s: s, channel: c, user: inputUser, caps: core.ClientCaps{MaxHeight: format.Height, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}, format: format, runner: runner, sourceKbps: sourceKbps, firstKbps: firstCopyKbps(l.picture.hardware)}
		} else {
			ss.mu.Lock()
			direct := ss.direct
			ssURL := ss.inputURL
			ss.mu.Unlock()
			cm := ss.cachedMasterFor(ssURL)
			if cm == nil && admitted != nil && admitted.link != nil && admitted.link.ss != nil {
				admitted.link.ss.mu.Lock()
				adURL := admitted.link.ss.inputURL
				admitted.link.ss.mu.Unlock()
				cm = admitted.link.ss.cachedMasterFor(adURL)
			}
			provider := &providerBroadcastPlanner{s: s, channel: c, format: format, runner: runner, ladder: newSteadyLadder(), direct: direct, manifest: cm}
			if admitted != nil {
				provider.startupOutage = admitted.outage
				if admitted.link != nil {
					provider.primed = admitted.link
					provider.ladder.next = admitted.link.src.ID
					provider.handoffSource = admitted.link.src.ID
					provider.handoffPosition = admitted.link.handoffPosition
				}
			}
			planner = provider
		}
		b, err := newBroadcast(s.serviceContext(), runner, planner, format)
		if err != nil {
			return nil, err
		}
		if admitted != nil {
			consumed = true
			b.steadyBitrate = admitted.shape.bitrateKbps
		}
		b.dvrCache = s.liveDVRCache()
		b.providerBacked = c.Kind == "iptv"
		b.picture, b.pictureGrant = l.picture, l.picture.grant
		started := time.Now()
		b.uhdWorks = s.noteUHDPicture
		b.uhdFailed = func() { s.noteUHDFailure(started) }
		b.picture.grant = nil
		b.renditionID = renditionID
		if c.Kind == "virtual" && b.picture.height > 0 {
			b.ladder = b.picture.ladder()
		}
		if reservation := b.pictureGrant; reservation != nil {
			granted = true
			context.AfterFunc(b.ctx, func() {
				b.wg.Wait() // its encoders have exited
				reservation.Release()
			})
		}
		if b.picture.height > 0 {
			budget, _ := s.continuousBudget()
			s.sessionLog(ss).Info("library channel picture selected", "height", b.picture.height, "bitrate_kbps", b.picture.kbps, "upgraded", b.picture.upgraded, "limit", b.picture.limit, "cpu_budget", formatCores(budget))
		}
		s.setBroadcastTimeshift(b, c)
		return b, nil
	}
	id := renditionID(outputHeight, bitrate, decision.AppliedAudioEffects())
	if c.Kind == "iptv" {
		s.sessionLog(ss).Info("live playback path selected", append([]any{"path", "steady", "width", format.Width, "height", format.Height, "fps", rate, "rendition_height", outputHeight, "bitrate_kbps", bitrate}, l.logAttrs...)...)
	}
	lease, err := s.broadcasts.acquire(ctx, key, id, decision, create, caps)
	if err != nil && outputHeight > 1080 && ctx.Err() == nil && !errors.Is(err, transcode.ErrTooManyTranscodes) && !errors.Is(err, core.ErrNotFound) && !errors.Is(err, context.Canceled) {
		err = fmt.Errorf("%w: %w", errUHDEncoder, err)
	}
	if err == nil && !l.late {
		if err = lease.awaitLimit(ctx); err != nil {
			lease.close()
			if errors.Is(err, errBroadcastRetired) && ctx.Err() == nil {
				// That encoder ended for playback. Join whatever serves this viewer now.
				if lease, err = s.broadcasts.acquire(ctx, key, id, decision, create, caps); err == nil {
					if err = lease.awaitLimit(ctx); err != nil {
						lease.close()
					}
				}
			}
		}
	}
	if err != nil {
		return nil, core.MediaInfo{}, err
	}
	if got := lease.height; lease.broadcast.shared() && got > 0 && got != outputHeight {
		// Sharing another picture, which may also be in another codec.
		v := &info.Streams[0]
		v.Codec, v.Profile, v.Width, v.Height = pictureCodec(got), pictureProfile(got), got*16/9, got
	}
	return lease, info, nil
}

// steadyRendition is one viewer's rendition of a Steady output: the source
// size and quality unless the viewer's own limits ask for less.
func steadyRendition(f transcode.RawFormat, full int, caps core.ClientCaps) (int, int) {
	height := f.Height
	if full <= 0 {
		full = steadyShapeFor(nil).bitrateKbps
	}
	bitrate := full
	for _, h := range []int{720, 576, 480} {
		if caps.MaxHeight > 0 && caps.MaxHeight < height && h < height && h <= caps.MaxHeight {
			bitrate = full * h * h / (height * height)
			height = h
		}
	}
	if caps.MaxHeight > 0 && caps.MaxHeight < height {
		height = max(2, caps.MaxHeight&^1)
		bitrate = full * height * height / (f.Height * f.Height)
	}
	if caps.MaxBitrateKbps > 0 && caps.MaxBitrateKbps < bitrate {
		bitrate = caps.MaxBitrateKbps
		for _, h := range []int{720, 576, 480} {
			if h < height && bitrate*height*height/(h*h) <= full {
				height = h
				break
			}
		}
	}
	return height, max(bitrate, 500)
}

func (p *scheduleBroadcastPlanner) introPlan(now time.Time) (broadcastPlan, time.Duration) {
	titleDuration := p.segmentDuration()
	p.mu.Lock()
	for _, programme := range p.window {
		if now.Before(programme.Start) || !now.Before(programme.End) {
			continue
		}
		if interstitial(programme.Item) || programme.Item.Slate == offAirSlate {
			p.mu.Unlock()
			return broadcastPlan{}, 0
		}
		titleDuration = min(titleDuration, programme.End.Sub(now))
		break
	}
	p.mu.Unlock()
	c := p.s.personalChannel(p.s.serviceContext(), p.channel, &p.user)
	if welcome, ok := p.s.personalWelcome(c, now); ok {
		p.joinAt = welcome.End
		return p.programme(welcome), welcome.End.Sub(now)
	}
	if p.s.o.Graphics != nil {
		request, _ := p.momentRequestAt(now)
		if request.Moment == "tonight" || request.Moment == "upnext" {
			title := p.momentScreenAt(now)
			title.id = "intro-" + title.id
			// The unscheduled tune title covers acquisition only. The programme
			// opens concurrently and takes over on its first decoded picture.
			title.fill = true
			p.joinAt = now
			return title, titleDuration
		}
	}
	if c.Look == nil || !c.Look.Ident || p.s.o.Graphics == nil {
		return broadcastPlan{}, 0
	}
	request := p.s.clipRequest(c, Programme{ChannelID: c.ID, Item: Item{Slate: "ident"}})
	clip, ok := p.s.o.Graphics.Clip(context.Background(), request)
	if !ok || clip.Duration <= 0 || clip.Duration%segmentDuration != 0 {
		return broadcastPlan{}, 0
	}
	return broadcastPlan{element: "ident", id: "intro-" + c.ID, fill: true, open: func(ctx context.Context) (transcode.Decoder, func(), error) {
		return p.s.openGraphicsDecoder(ctx, p.runner, request, p.format, false)
	}}, min(clip.Duration, 4*time.Second)
}
