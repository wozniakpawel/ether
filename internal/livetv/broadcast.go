package livetv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func (b *broadcast) atSegmentBoundary() bool {
	// The exact rational frame time is a segment multiple every
	// divisor/gcd frames, even when that frame time has fractional nanos.
	divisor := int64(b.segment) * int64(b.format.FPSNum)
	a, c := divisor, int64(time.Second)*int64(b.format.FPSDen)
	for c != 0 {
		a, c = c, a%c
	}
	return b.tick%(divisor/a) == 0
}

const broadcastPrewarm = 20 * time.Second
const programmePrewarm = 3 * time.Minute
const broadcastStall = 1500 * time.Millisecond

// filmHold is how long the last picture of a film or episode stands while it is
// opened again. Most open sooner. Then the screen says that it is reconnecting.
const filmHold = 10 * time.Second

// broadcastMostLate is how far a 4K title may run behind the schedule.
const broadcastMostLate = 10 * time.Second

// reducedMostLate is the same for a 4K copy shown at 1080p. The graphics card
// is usually busy then: a copy that keeps falling behind gives way sooner.
const reducedMostLate = 5 * time.Second

// broadcastStallReport is a pipeline delay worth naming in the log: a
// quarter of the client's margin at 2 s segments.
const broadcastStallReport = 250 * time.Millisecond

// Bridge an isolated missed A/V pair with programme audio. A sustained gap
// keeps the last picture and fades to silence before the outage screen.
const liveAudioBridge = 120 * time.Millisecond

// gcSummary is the Go runtime's recent collection cost, to tell a process
// pause from an encoder stall.
func gcSummary() string {
	var stats debug.GCStats
	debug.ReadGCStats(&stats)
	last := time.Duration(0)
	if len(stats.Pause) > 0 {
		last = stats.Pause[0]
	}
	return fmt.Sprintf("num=%d lastPause=%s totalPause=%s", stats.NumGC, last, stats.PauseTotal)
}

// Resolving/seek/probe may take several round trips before the first picture.
// Startup waits on the screen; the 1.5 s deadline applies after input is flowing.
const broadcastStartup = 45 * time.Second

// A cold programme gets a bounded source-and-picture admission window.
// Its title holds while alternate releases and substitutes are prepared.
const broadcastColdProgrammeWait = 20 * time.Second
const broadcastIdle = 5 * time.Second

// Decoded 4K pictures an input keeps ahead, whatever memory the server has.
// With the six its decoder can hold, a programme is one second ahead at 30
// pictures a second: 30 pictures or 373 MB, where three seconds took 1.3 GB.
const (
	largeProgrammePictures = 24
	largeOtherPictures     = 4 // titles, screens and other graphics
)
const broadcastDVR = 30 * time.Minute

// broadcastPlan is immutable. Open performs blocking resolution away from the
// frame clock. Its release closes the playback/provider reservation exactly once.
type broadcastPlan struct {
	airing                 Programme // what it airs, as the channel's plan has it
	blockID                string
	mediaKey               core.RatingKey
	sourceOffset           time.Duration
	interstitial, fallback bool
	liveMoment             bool
	element                string
	policy                 *broadcastPolicyTag
	fill                   bool
	programme              bool
	id                     string
	start, end             time.Time
	open                   func(context.Context) (transcode.Decoder, func(), error)
	failed                 func(error) time.Time
}
type broadcastPlanner interface {
	plans(time.Time) (broadcastPlan, *broadcastPlan)
}
type broadcastRendition struct {
	kbps         int // bitrate ceiling
	audioEffects core.AudioEffects
	startSeq     int64
	origin       time.Time
	originErr    error
	originDone   chan struct{}
	height       int
	id           string
	encoder      transcode.ContinuousEncoder
	queue        *broadcastFrameQueue
	cancel       context.CancelFunc
	viewers      int
	// started is set on the first tick queued to this rendition; see
	// tickCycle for why that tick must be in phase with tick zero.
	started bool
	// Below is guarded by broadcast.mu, except health, which only the
	// rendition's watcher uses.
	grant    *transcode.ChannelGrant
	own      pictureStep             // what it is for, and never exceeds
	now      pictureStep             // what it encodes
	busy     bool                    // now is held down because the server could not keep up
	limits   map[int]int             // bitrate limits of the viewers on it, and how many have each
	alone    map[*broadcastLease]int // lower limits their viewers get once nobody else watches
	stepSeq  int64                   // first segment of the current bitrate
	change   *stepChange
	failures int
	retryAt  time.Time // no change before this
	health   pictureHealth
}
type broadcastMomentInput struct {
	fallback bool
	end      time.Time
}
type broadcastInput struct {
	policy                  *broadcastPolicyTag
	source                  programmeTiming
	decodedFrames           int64 // written before sending the terminal error
	logger                  *slog.Logger
	openedAt, outputOrigin  time.Time
	readyAt                 time.Time // published with the first frame
	wallStart               time.Time
	parkedDuration          atomic.Int64
	fpsNum, fpsDen          int
	mostLate                time.Duration // a late picture moves this input's clock, up to this
	shifted                 time.Duration // by this much so far
	overlays                *programmeOverlays
	started                 time.Time
	lastFrameAt             time.Time // on the output's clock
	lastPictureAt           time.Time // the same picture in real time
	stalledNoted            bool
	plan                    broadcastPlan
	decoder                 transcode.Decoder
	release                 func()
	ctx                     context.Context
	cancel                  context.CancelFunc
	frames                  chan transcode.RawFrame
	elastic                 *transcode.RawElastic // nil for a fixed-depth input
	errs                    chan error
	activate                chan struct{}
	activateOnce, closeOnce sync.Once
	runMu                   sync.Mutex
	closing                 bool
	runDone                 chan struct{}
	releaseLookahead        func()
}

func (i *broadcastInput) close() {
	if i == nil {
		return
	}
	i.closeOnce.Do(func() {
		i.runMu.Lock()
		i.closing = true
		done := i.runDone
		i.runMu.Unlock()
		i.cancel()
		i.decoder.Close()
		if done != nil {
			<-done
		}
		i.discardFrames()
		if i.releaseLookahead != nil {
			i.releaseLookahead()
		}
		if i.release != nil {
			i.release()
		}
	})
}
func (i *broadcastInput) discardFrames() {
	for {
		select {
		case frame, ok := <-i.frames:
			if !ok {
				return
			}
			frame.ReleaseVideo()
		default:
			return
		}
	}
}

func (i *broadcastInput) run(plan broadcastPlan) {
	i.runMu.Lock()
	if i.closing {
		i.runMu.Unlock()
		return
	}
	i.runDone = make(chan struct{})
	i.runMu.Unlock()
	defer close(i.runDone)
	// The airing plan may be replaced on the frame clock while this reader runs.
	// Decoder diagnostics use the immutable plan captured before launch.
	defer func() {
		close(i.frames)
		if i.ctx.Err() != nil {
			i.discardFrames()
		}
	}()
	frameNo := int64(0)
	for {
		// Decode ahead only as far as the output's share of the budget allows.
		if err := i.elastic.Acquire(i.ctx); err != nil {
			return
		}
		frame, err := i.decoder.Next(i.ctx)
		if err != nil {
			i.decodedFrames = frameNo
			select {
			case i.errs <- err:
			default:
			}
			return
		}
		frameNo++
		if !i.wallStart.IsZero() {
			now := time.Now()
			frameDur := time.Second * time.Duration(i.fpsDen) / time.Duration(i.fpsNum)
			at := i.wallStart.Add(time.Duration(i.parkedDuration.Load())).Add(time.Duration(frameNo-1) * frameDur)
			// Admit the first picture even when opening/decoding took longer
			// than one frame. Otherwise a reader below real time discards every
			// picture forever, so playout never starts its running stall timer.
			if late := now.Sub(at.Add(frameDur)); late > 0 && !i.readyAt.IsZero() {
				// A 4K decoder is hardly faster than the film. Dropping pictures
				// until it is on time again would stop the film for seconds, so
				// the film goes on where it is, a little behind the schedule.
				if i.shifted+late > i.mostLate {
					frame.ReleaseVideo()
					continue
				}
				i.shifted += late
				i.parkedDuration.Add(int64(late))
			}
		}
		if i.readyAt.IsZero() {
			i.readyAt = time.Now()
			if i.logger != nil {
				i.logger.Debug("broadcast decoder ready", "input", plan.id, "programme", plan.programme, "prepareLatency", i.readyAt.Sub(i.openedAt), "sinceOutputStart", i.readyAt.Sub(i.outputOrigin))
			}
		}
		select {
		case i.frames <- frame:
		case <-i.ctx.Done():
			frame.ReleaseVideo()
			return
		}
		select {
		case <-i.activate:
		case <-i.ctx.Done():
			return
		}
	}
}

// took reports that playout took a picture from the input, which may let its
// decoder work further ahead.
func (i *broadcastInput) took() {
	if i != nil {
		i.elastic.Consumed()
	}
}

func (i *broadcastInput) activateNow() {
	if i != nil {
		i.activateOnce.Do(func() { close(i.activate) })
	}
}

type broadcastPrepared struct {
	input *broadcastInput
	err   error
	plan  broadcastPlan
}
type broadcast struct {
	startupUntil         time.Time
	share                *transcode.RawShare // this output's share of the raw lookahead budget, while it runs
	startupTarget        time.Duration
	lead                 time.Duration // media clock minus production clock
	bursting, burstReady bool
	waitingProgramme     bool
	introShownAt         time.Time
	introInput           *broadcastInput
	continuation         *broadcastInput
	continuationPlan     broadcastPlan
	continuationFrame    transcode.RawFrame
	continuationUntil    time.Time
	lastPodPlan          broadcastPlan
	lastPodFrame         transcode.RawFrame
	introFallback        bool
	introFade            *broadcastInput
	introFadeFrame       transcode.RawFrame
	introFadeStart       time.Time
	logger               *slog.Logger
	intro                broadcastPlan
	introUntil           time.Time
	dvr                  time.Duration
	dvrCache             *transcode.LiveDVRCache
	dvrLiveWindow        time.Duration
	black                []byte
	viewers              int
	attaching            int
	hadViewer            bool
	startMu              sync.Mutex
	ctx                  context.Context
	cancel               context.CancelFunc
	format               transcode.RawFormat
	planner              broadcastPlanner
	runner               transcode.ContinuousRunner
	origin               time.Time
	lastSeq              int64
	haveSeq              bool
	mu                   sync.Mutex
	renditions           map[string]*broadcastRendition
	lastViewer           time.Time
	providerBacked       bool
	closed               bool
	wg                   sync.WaitGroup
	prepared             chan broadcastPrepared
	current, next        *broadcastInput
	replacing            *broadcastInput
	later                map[string]*broadcastInput
	future               map[string]broadcastPlan
	opening              map[string]bool
	openingAt            map[string]time.Time
	retry                map[string]time.Time
	nextRetrySweep       time.Time
	lastFrame            transcode.RawFrame
	freshAt              time.Time
	liveFreshAt          time.Time // wall time of the last live A/V tick
	livePCM              []byte
	liveConcealed        bool
	fade                 pcmFade
	fallback             *broadcastInput
	momentCard           *broadcastInput
	momentCardPlan       broadcastPlan
	momentCardFrame      transcode.RawFrame
	momentCardPending    transcode.RawFrame
	introPending         transcode.RawFrame
	screenPlan           broadcastPlan
	retryRequests        chan struct{}
	mode                 string
	plannedID            string
	momentInputs         map[string]broadcastMomentInput
	tick                 int64
	// yieldIdle asks the registry to close outputs nobody is watching when
	// this output hits the stream limit (see broadcastRegistry.yieldIdle).
	yieldIdle func(except *broadcast) bool
	// created is when the output was made; a cold provider tune may hold its
	// first tick up to coldWait for the first real picture.
	created  time.Time
	coldWait time.Duration
	// burstNoWait marks a live input: its startup burst only runs over
	// pictures already decoded and ends at the first tick without one.
	burstNoWait  bool
	burstPicture time.Time // wall time of the last fresh picture
	// segment is the published segment duration (the target duration).
	segment     time.Duration
	clockWarned time.Time
	// steadyBitrate is a provider output's full-quality bitrate ceiling,
	// shared by every viewer that joins it.
	steadyBitrate int
	// picture is a library output's picture, chosen when it starts.
	picture libraryPicture
	// ladder is a library channel's shared pictures; empty for other outputs,
	// which keep a rendition for each limit.
	ladder       pictureLadder
	uhdWorks     func()                         // a 4K encoder made its first piece
	uhdFailed    func()                         // a 4K encoder stopped
	reduced      atomic.Pointer[libraryPicture] // the 1080p picture a 4K channel went to
	renditionID  func(height, kbps int, effects core.AudioEffects) string
	pictureGrant *transcode.ChannelGrant // reserved with the picture, for its first encoder
	// airedProgramme latches at the first programme picture. Before it, a
	// cold programme holds the opening look until coldHoldUntil rather
	// than falling to the screen (whose styled card is the off-air scene).
	airedProgramme bool
	coldHoldUntil  time.Time
	coldHoldFrame  transcode.RawFrame
	holdMode       string
	holdSince      time.Time
	pacer          *reservePacer
	// healthAt is when the frame clock last logged a live health line.
	healthAt   time.Time
	stallSince time.Time
	refillAt   time.Time
	// lastFresh is whether the last published tick carried a new picture.
	lastFresh bool
}

func newBroadcast(ctx context.Context, runner transcode.ContinuousRunner, planner broadcastPlanner, format transcode.RawFormat) (*broadcast, error) {
	if err := validateRawFormat(format); err != nil {
		return nil, err
	}
	if runner == nil || planner == nil {
		return nil, fmt.Errorf("broadcast requires runners and a planner")
	}
	ctx, cancel := context.WithCancel(ctx)
	b := &broadcast{ctx: ctx, cancel: cancel, runner: runner, planner: planner, format: format, origin: time.Now(), black: blackFrame(format, 0).Video, dvr: broadcastDVR, renditions: map[string]*broadcastRendition{}, opening: map[string]bool{}, openingAt: map[string]time.Time{}, retry: map[string]time.Time{}, prepared: make(chan broadcastPrepared, 4), retryRequests: make(chan struct{}, 1), lastViewer: time.Now(), pacer: newReservePacer(format)}
	b.created = b.origin
	b.segment = segmentDuration
	if source, ok := planner.(interface{ segmentDuration() time.Duration }); ok {
		b.segment = source.segmentDuration()
	}
	b.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	if source, ok := planner.(interface{ coldWait() time.Duration }); ok {
		b.coldWait = source.coldWait()
		b.burstNoWait = true
	}
	if source, ok := planner.(interface{ bindRetry(func()) }); ok {
		source.bindRetry(b.requestRetry)
	}
	b.later = map[string]*broadcastInput{}
	b.future = map[string]broadcastPlan{}
	if source, ok := planner.(interface{ startupLead() time.Duration }); ok {
		b.startupTarget = source.startupLead()
	}
	if source, ok := planner.(interface{ broadcastLogger() *slog.Logger }); ok {
		b.logger = source.broadcastLogger()
	}
	if lifecycle, ok := planner.(interface{ startPlanner(context.Context) }); ok {
		lifecycle.startPlanner(ctx)
	}
	if planner, ok := planner.(interface {
		introPlan(time.Time) (broadcastPlan, time.Duration)
	}); ok {
		intro, d := planner.introPlan(b.origin)
		if intro.id != "" {
			intro.id = "cold-" + intro.id
		}
		b.intro = intro
		b.introUntil = b.origin.Add(d)
	}
	return b, nil
}

// Decoder shutdown waits for ffmpeg and playback reservations. It must never
// block the frame clock at a scheduled cut. close still joins these workers.
func (b *broadcast) closeInput(input *broadcastInput) {
	if input == nil {
		return
	}
	input.cancel()
	b.wg.Add(1)
	go func() { defer b.wg.Done(); input.close() }()
}

func (b *broadcast) start() {
	if b.startupTarget > 0 {
		b.startupUntil = time.Now().Add(20 * time.Second)
	}
	b.share = transcode.NewRawShare(b.format)
	b.wg.Add(1)
	go func() { defer b.wg.Done(); b.run() }()
}
func (b *broadcast) close() {
	b.startMu.Lock()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		b.startMu.Unlock()
		b.wg.Wait()
		return
	}
	b.closed = true
	b.cancel()
	b.mu.Unlock()
	b.startMu.Unlock()
	b.wg.Wait()
}
func (b *broadcast) hasIdleRenditionLocked() bool {
	for _, r := range b.renditions {
		if r.viewers <= 0 {
			return true
		}
	}
	return false
}

func (b *broadcast) dropIdleRenditions() bool {
	if !b.startMu.TryLock() {
		return false
	}
	defer b.startMu.Unlock()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	var idle []*broadcastRendition
	for id, r := range b.renditions {
		if r.viewers <= 0 {
			b.noteRenditionSeqLocked(r)
			delete(b.renditions, id)
			r.cancel()
			idle = append(idle, r)
		}
	}
	b.mu.Unlock()
	for _, r := range idle {
		b.closeEncoder(r)
	}
	return len(idle) > 0
}

func (b *broadcast) noteRenditionSeqLocked(r *broadcastRendition) {
	if r == nil || r.encoder == nil {
		return
	}
	if latest, ok := r.encoder.Segments().Latest(); ok && (!b.haveSeq || latest.Seq > b.lastSeq) {
		b.lastSeq = latest.Seq
		b.haveSeq = true
	}
}

func (b *broadcast) nextStartSeqLocked() int64 {
	have := b.haveSeq
	maxSeq := b.lastSeq
	for _, r := range b.renditions {
		if latest, ok := r.encoder.Segments().Latest(); ok && (!have || latest.Seq > maxSeq) {
			maxSeq = latest.Seq
			have = true
		}
	}
	if !have {
		return 0
	}
	// Start joining renditions in steady state (>= max startup ladder length 5)
	// so every new segment has full target duration and continues monotonically.
	return max(maxSeq+1, 5)
}

func (b *broadcast) openingHoldBudget() time.Duration {
	return max(5*time.Second, b.segment*3/4)
}

func (b *broadcast) awaitRenditionOrigin(ctx context.Context, id string) {
	b.mu.Lock()
	r := b.renditions[id]
	var done <-chan struct{}
	if r != nil {
		done = r.originDone
	}
	b.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	case <-b.ctx.Done():
	}
}

func (b *broadcast) addRendition(ctx context.Context, id string, decision core.Decision, caps ...core.ClientCaps) (transcode.SegmentIndex, error) {
	r, _, err := b.attachRendition(ctx, id, decision, caps...)
	if err != nil {
		return nil, err
	}
	return r.encoder.Segments(), nil
}

func (b *broadcast) attachRendition(ctx context.Context, id string, decision core.Decision, caps ...core.ClientCaps) (*broadcastRendition, bool, error) {
	b.startMu.Lock()
	defer b.startMu.Unlock()
	var clientCaps core.ClientCaps
	if len(caps) > 0 {
		clientCaps = caps[0]
	}
	return b.attachLocked(ctx, id, decision, clientCaps)
}

// attachLocked is attachRendition with startMu held.
func (b *broadcast) attachLocked(ctx context.Context, id string, decision core.Decision, clientCaps core.ClientCaps) (*broadcastRendition, bool, error) {
	if decision.MaxHeight > 1080 && b.reduced.Load() != nil {
		// Chosen before the channel went to 1080p. It never goes back up.
		id, decision = b.reducedStep(decision, clientCaps)
	}
	b.mu.Lock()
	if b.closed || b.ctx.Err() != nil {
		b.mu.Unlock()
		return nil, false, core.ErrNotFound
	}
	if r := b.renditions[id]; r != nil {
		wasIdle := r.viewers <= 0
		b.joinLocked(r, clientCaps)
		enc := r.encoder
		b.mu.Unlock()
		if wasIdle {
			if sg, ok := enc.(interface{ SetSlotGroup(string) }); ok {
				sg.SetSlotGroup(clientCaps.MultiviewGroup)
			}
		}
		return r, true, nil
	}
	var idle []*broadcastRendition
	for rid, r := range b.renditions {
		if r.viewers <= 0 {
			b.noteRenditionSeqLocked(r)
			delete(b.renditions, rid)
			r.cancel()
			idle = append(idle, r)
		}
	}
	b.mu.Unlock()
	for _, r := range idle {
		b.closeEncoder(r)
	}
	r, err := b.startRendition(ctx, id, decision, clientCaps)
	if !b.shared() || !errors.Is(err, transcode.ErrTooManyTranscodes) || ctx.Err() != nil {
		return r, false, err
	}
	// No encoder is free. The full picture is worth ending a spare smaller one
	// for, and so is not lowering it; everyone else shares what runs.
	full := b.steps().step(clientCaps).same(b.steps().full)
	effects := decision.AppliedAudioEffects()
	b.mu.Lock()
	if place := b.placeLocked(effects, clientCaps); place != nil && !full && !b.isFull(place) {
		b.joinLocked(place, clientCaps)
		b.mu.Unlock()
		return place, true, nil
	}
	spare := b.spareLocked()
	b.mu.Unlock()
	if spare != nil {
		b.dropRendition(spare.id, spare)
		b.closeEncoder(spare)
		r, err = b.startRendition(ctx, id, decision, clientCaps)
	}
	if errors.Is(err, transcode.ErrTooManyTranscodes) && ctx.Err() == nil {
		b.mu.Lock()
		defer b.mu.Unlock()
		if place := b.placeLocked(effects, clientCaps); place != nil {
			b.joinLocked(place, clientCaps)
			return place, true, nil
		}
	}
	return r, false, err
}

// joinLocked adds a viewer to r and lowers it to their limit if it is above.
func (b *broadcast) joinLocked(r *broadcastRendition, caps core.ClientCaps) {
	b.watchLocked(r, caps.MaxBitrateKbps)
	b.viewers++
	b.hadViewer = true
	b.lastViewer = time.Now()
}

func (b *broadcast) watchLocked(r *broadcastRendition, limit int) {
	r.viewers++
	if !b.shared() {
		return
	}
	b.limitLocked(r, limit)
	b.updateExtraLocked()
}

// limitLocked counts one viewer's bitrate limit on r and lowers it if needed.
func (b *broadcast) limitLocked(r *broadcastRendition, limit int) {
	if limit > 0 {
		if r.limits == nil {
			r.limits = map[int]int{}
		}
		r.limits[limit]++
	}
	if heading, busy := r.headingLocked(); b.wantLocked(r, busy).kbps < heading.kbps {
		b.settleLocked(r, busy)
	}
}

func (b *broadcast) unlimitLocked(r *broadcastRendition, limit int) {
	if r.limits[limit] > 1 {
		r.limits[limit]--
	} else {
		delete(r.limits, limit)
	}
}

// closeEncoder waits for r's encoder to exit, then returns its reservation.
func (b *broadcast) closeEncoder(r *broadcastRendition) {
	_ = r.encoder.Close()
	b.mu.Lock()
	grant := r.grant
	r.grant = nil
	b.mu.Unlock()
	grant.Release()
}

// reserveRendition takes the reservation a new encoder runs under.
func (b *broadcast) reserveRendition(step pictureStep) (*transcode.ChannelGrant, error) {
	if step.height == b.steps().full.height {
		b.mu.Lock()
		grant := b.pictureGrant
		b.pictureGrant = nil
		b.mu.Unlock()
		if grant != nil {
			return grant, grant.Replace(b.channelWork(step))
		}
	}
	reserver, ok := b.runner.(channelReserver)
	if !ok {
		return nil, nil
	}
	grant, err := reserver.ReserveChannelWork(b.channelWork(step))
	if errors.Is(err, transcode.ErrNoChannelCapacity) {
		err = fmt.Errorf("%w: %w", err, transcode.ErrTooManyTranscodes)
	}
	return grant, err
}

// startRendition starts one encoder. startMu is held.
func (b *broadcast) startRendition(ctx context.Context, id string, decision core.Decision, clientCaps core.ClientCaps) (*broadcastRendition, error) {
	b.mu.Lock()
	if b.closed || b.ctx.Err() != nil {
		b.mu.Unlock()
		return nil, core.ErrNotFound
	}
	if len(b.renditions) >= broadcastRenditionLimit {
		b.mu.Unlock()
		return nil, fmt.Errorf("channel rendition limit reached: %w", transcode.ErrTooManyTranscodes)
	}
	startSeq := b.nextStartSeqLocked()
	b.mu.Unlock()
	r := &broadcastRendition{audioEffects: decision.AppliedAudioEffects()}
	step := pictureStep{height: decision.MaxHeight, kbps: decision.BitrateKbps}
	step.optional = step.same(b.steps().full) && b.steps().full.optional
	r.own = step
	if limit := clientCaps.MaxBitrateKbps; b.shared() && limit > 0 {
		r.limits = map[int]int{limit: 1}
		if limit < step.kbps {
			step.kbps, step.optional = limit, false
			decision.BitrateKbps = limit
		}
	}
	r.now = step
	grant, err := b.reserveRendition(step)
	if err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(b.ctx)
	stop := context.AfterFunc(ctx, cancel)
	encoder, err := b.runner.StartEncoder(lifetime, transcode.EncoderRequest{SessionID: id, Grant: grant, Source: b.format, Decision: decision, ClientCaps: clientCaps, SegmentDuration: b.segment, DVRWindow: b.dvr, DVRCache: b.dvrCache, DVRLiveWindow: b.dvrLiveWindow, LiveSource: b.burstNoWait, StartSeq: startSeq,
		HardwareOnly: b.picture.hardware && decision.MaxHeight > 1080, KeepOneFree: clientCaps.GuidePreview && decision.MaxHeight > 1080 && b.shared()})
	stop()
	if err != nil {
		cancel()
		grant.Release()
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, err
	}
	if ctx.Err() != nil || b.ctx.Err() != nil {
		cancel()
		encoder.Close()
		grant.Release()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, context.Canceled
	}
	r.grant, r.startSeq, r.originDone, r.height, r.kbps, r.id, r.encoder, r.cancel, r.viewers = grant, startSeq, make(chan struct{}), decision.MaxHeight, decision.BitrateKbps, id, encoder, cancel, 1
	r.queue = newBroadcastFrameQueue((b.format.FPSNum + b.format.FPSDen - 1) / b.format.FPSDen)
	b.mu.Lock()
	if b.closed || b.ctx.Err() != nil {
		b.mu.Unlock()
		cancel()
		b.closeEncoder(r)
		return nil, core.ErrNotFound
	}
	b.renditions[id] = r
	b.viewers++
	b.hadViewer = true
	b.lastViewer = time.Now()
	b.updateExtraLocked()
	b.wg.Add(2)
	if b.shared() {
		b.wg.Add(1)
		go func() { defer b.wg.Done(); b.watchPicture(lifetime, r) }()
	}
	b.mu.Unlock()
	r.queue.guarantee(broadcastGuaranteedPictures, rawPictureBytes(b.format))
	go func() {
		defer b.wg.Done()
		defer b.closeEncoder(r)
		defer r.queue.close()
		write := encoder.Write
		if shared, ok := encoder.(interface {
			WriteShared(context.Context, transcode.RawFrame) error
		}); ok {
			write = shared.WriteShared
		}
		for {
			frame, ok := r.queue.pop(lifetime)
			if !ok {
				return
			}
			began := time.Now()
			err := write(lifetime, frame)
			frame.ReleaseVideo()
			if err != nil {
				b.logger.Warn("broadcast rendition write stopped", "rendition", id, "reason", err)
				if b.picture.height > 1080 && decision.MaxHeight > 1080 && lifetime.Err() == nil {
					if b.uhdFailed != nil {
						b.uhdFailed()
					}
					b.continueReduced(decision)
				}
				b.dropRendition(id, r)
				return
			}
			// A live client allows one segment of lateness: name the stage
			// whenever the encoder itself stops taking pictures.
			if blocked := time.Since(began); blocked >= broadcastStallReport {
				details := ""
				if source, ok := encoder.(interface{ Diagnostics() string }); ok {
					details = source.Diagnostics()
				}
				b.logger.Warn("broadcast encoder stopped accepting pictures", "rendition", id, "blocked", blocked, "schedLate", transcode.SchedulerLate(blocked+time.Second), "encoder", details, "gc", gcSummary())
			}
		}
	}()
	go func() {
		defer b.wg.Done()
		index := encoder.Segments()
		var first transcode.Segment
		var err error
		if segments := index.Since(-1, 1); len(segments) > 0 {
			first = segments[0]
		} else {
			first, err = index.Wait(lifetime, -1)
		}
		if err == nil && first.Seq != startSeq && first.Seq != 0 {
			err = fmt.Errorf("continuous encoder did not expose its first segment")
		}
		b.mu.Lock()
		r.origin = first.Start
		r.originErr = err
		if err == nil {
			if !b.haveSeq || first.Seq > b.lastSeq {
				b.lastSeq = first.Seq
				b.haveSeq = true
			}
		}
		close(r.originDone)
		b.mu.Unlock()
		if err != nil {
			return
		}
		if b.picture.height > 1080 && decision.MaxHeight > 1080 && b.uhdWorks != nil {
			b.uhdWorks()
		}
		last := first
		for _, count := range []int64{1, 3, 6} {
			for last.Seq-first.Seq < count-1 {
				last, err = index.Wait(lifetime, last.Seq)
				if err != nil {
					return
				}
			}
			b.logger.Debug("broadcast startup media published", "rendition", id, "segments", last.Seq-first.Seq+1,
				"elapsed", time.Since(b.created), "mediaDuration", last.Start.Add(last.Duration).Sub(first.Start),
				"publishedLead", time.Until(last.Start.Add(last.Duration)))
		}
	}()
	return r, nil
}
func (b *broadcast) dropRendition(id string, r *broadcastRendition) {
	b.mu.Lock()
	if b.renditions[id] == r {
		b.noteRenditionSeqLocked(r)
		delete(b.renditions, id)
		r.cancel()
		b.lastViewer = time.Now()
		b.updateExtraLocked()
	}
	b.mu.Unlock()
}
func (b *broadcast) releaseRendition(id string, attached *broadcastRendition, limit int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.viewers > 0 {
		b.viewers--
	}
	b.lastViewer = time.Now()
	if r := b.renditions[id]; r != nil && (attached == nil || attached == r) {
		b.lastViewer = time.Now()
		b.leaveLocked(r, limit)
	}
}
func (b *broadcast) leaveLocked(r *broadcastRendition, limit int) {
	r.viewers--
	b.unlimitLocked(r, limit)
	if r.viewers == 1 {
		for l, kbps := range r.alone {
			go l.limitTo(kbps, pictureStep{}) // false for one that left
		}
		r.alone = nil
	}
	if r.viewers <= 0 && len(b.renditions) > 1 {
		b.noteRenditionSeqLocked(r)
		delete(b.renditions, r.id)
		r.cancel()
	}
	b.updateExtraLocked()
}
func (b *broadcast) idle(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.viewers == 0 && b.attaching == 0 && now.Sub(b.lastViewer) >= broadcastIdle
}
func (b *broadcast) open(plan broadcastPlan, now time.Time) {
	if b.current != nil && !b.current.stalledNoted && !b.current.lastFrameAt.IsZero() && resumesBroadcastInput(b.current.plan, plan) {
		return
	}
	if plan.id == b.intro.id && (b.introFallback || b.introInput != nil) {
		return
	}
	if b.momentInputs[plan.id].fallback {
		return
	}
	if plan.id == "" || plan.open == nil || b.opening[plan.id] || now.Before(b.retry[plan.id]) {
		return
	}
	b.opening[plan.id] = true
	b.openingAt[plan.id] = time.Now()
	age := time.Duration(0)
	if !plan.start.IsZero() {
		age = now.Sub(plan.start)
	}
	b.logger.Debug("broadcast decoder prepare started", "input", plan.id, "offsetAge", age)
	// The run loop slides origin during a cold start; the preparer reads a copy.
	origin := b.origin
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		began := time.Now()
		d, release, err := plan.open(b.ctx)
		result := broadcastPrepared{plan: plan, err: err}
		defer func() {
			if b.ctx.Err() != nil && result.input != nil {
				result.input.close()
			}
		}()
		if err == nil {
			if d == nil {
				err = fmt.Errorf("decoder opener returned no decoder")
				result.err = err
			} else {
				result.input = newSharedBroadcastInput(b.ctx, plan, d, release, b.format, b.share)
				result.input.logger = b.logger
				result.input.openedAt = began
				result.input.outputOrigin = origin
			}
		}
		if err != nil {
			if d != nil {
				d.Close()
			}
			if release != nil {
				release()
			}
		}
		select {
		case b.prepared <- result:
		case <-b.ctx.Done():
			if result.input != nil {
				result.input.close()
			}
		}
	}()
}
func (b *broadcast) accept(now time.Time, current broadcastPlan, next *broadcastPlan) {
	for {
		select {
		case result := <-b.prepared:
			delete(b.opening, result.plan.id)
			delete(b.openingAt, result.plan.id)
			if result.err != nil {
				if result.plan.id == current.id && b.current != nil && !b.current.stalledNoted && !b.current.lastFrameAt.IsZero() && b.burstNoWait && current.programme && current.mediaKey == 0 {
					continue
				}
				b.noteFailure(result.plan, result.err, now)
				if result.plan.id == b.intro.id {
					b.introUntil = now
				}
				continue
			}
			input := result.input
			if input.matchesProgramme(current) {
				input.plan = current
				result.plan = current
			} else if next != nil && input.matchesProgramme(*next) {
				input.plan = *next
				result.plan = *next
			}
			if b.momentInputs[result.plan.id].fallback {
				b.closeInput(input)
				continue
			}
			if result.plan.id == b.continuationPlan.id {
				b.closeInput(b.continuation)
				b.continuation = input
				input.activateNow()
			} else if result.plan.id == b.intro.id {
				if b.introFallback {
					b.closeInput(input)
					continue
				}
				b.closeInput(b.introInput)
				b.introInput = input
				input.started = now
				input.activateNow()
			} else if result.plan.id == current.id {
				if b.current != nil && b.current.stalledNoted {
					b.closeInput(b.replacing)
					b.replacing = input
					input.started = now
					input.activateNow()
				} else if b.current != nil && !b.current.lastFrameAt.IsZero() && b.burstNoWait && current.programme && current.mediaKey == 0 {
					// Primary live input recovered while replacement was opening:
					// keep the running input and discard the replacement.
					b.closeInput(input)
					if pl, ok := b.planner.(interface{ abortReplacement() }); ok {
						pl.abortReplacement()
					}
					continue
				} else {
					b.closeInput(b.replacing)
					b.replacing = nil
					b.closeInput(b.current)
					b.current = input
					input.started = now
					input.activateNow()
					if pl, ok := b.planner.(interface{ commitReplacement() }); ok {
						pl.commitReplacement()
					}
				}
			} else if result.plan.id == b.momentCardPlan.id {
				b.closeInput(b.momentCard)
				b.momentCard = input
				input.activateNow()
				input.started = now
			} else if result.plan.id == b.screenPlan.id {
				b.closeInput(b.fallback)
				b.fallback = input
				input.activateNow()
				input.started = now
			} else if next != nil && result.plan.id == next.id {
				b.closeInput(b.next)
				b.next = input
			} else if _, ok := b.future[result.plan.id]; ok {
				b.closeInput(b.later[result.plan.id])
				b.later[result.plan.id] = input
			} else {
				b.closeInput(input)
				continue
			}
			b.wg.Add(1)
			plan := input.plan
			go func() { defer b.wg.Done(); input.run(plan) }()
		default:
			return
		}
	}
}
func (b *broadcast) noteFailure(p broadcastPlan, err error, now time.Time) {
	details := ""
	if b.current != nil && b.current.plan.id == p.id {
		d := b.current.decoder
		if wrapped, ok := d.(*overlayDecoder); ok {
			d = wrapped.Decoder
		}
		if source, ok := d.(interface{ Diagnostics() string }); ok {
			details = source.Diagnostics()
		}
	}
	b.logger.Debug("broadcast input abandoned", "input", p.id, "reason", err, "context", context.Cause(b.ctx), "decoder", details)
	retry := now.Add(15 * time.Second)
	if p.start.After(now) {
		// A prewarm cache miss is not a failed airing. Keep preparing until
		// the boundary; rendering may still be running in the background.
		retry = now.Add(time.Second)
	} else if p.failed != nil {
		retry = p.failed(err)
		if p.mediaKey != 0 {
			// The planner counts in real time, the output's clock runs ahead.
			retry = retry.Add(max(0, time.Until(now)))
		}
	}
	// Channels left in their idle grace still hold stream slots. A viewer who
	// switches channels must not wait out that grace on a limited server.
	if errors.Is(err, core.ErrStreamLimit) && b.yieldIdle != nil && b.yieldIdle(b) {
		if soon := now.Add(time.Second); soon.Before(retry) {
			retry = soon
		}
	}
	b.retry[p.id] = retry
}
func (b *broadcast) run() {
	defer func() {
		// Leave the budget last: inputs closed below are still members.
		defer b.share.Close()
		b.pacer.reset(nil)
		for _, f := range []*transcode.RawFrame{&b.lastFrame, &b.lastPodFrame, &b.continuationFrame, &b.introFadeFrame, &b.introPending, &b.momentCardPending, &b.momentCardFrame, &b.coldHoldFrame} {
			f.ReleaseVideo()
		}
		b.logger.Debug("broadcast stopped", "reason", context.Cause(b.ctx))
		b.cancel()
		if lifecycle, ok := b.planner.(interface{ closePlanner() }); ok {
			lifecycle.closePlanner()
		}
		b.mu.Lock()
		b.closed = true
		b.mu.Unlock()
		b.closeInput(b.current)
		b.closeInput(b.replacing)
		b.closeInput(b.next)
		for _, input := range b.later {
			b.closeInput(input)
		}
		b.closeInput(b.fallback)
		b.closeInput(b.momentCard)
		b.closeInput(b.introInput)
		b.closeInput(b.continuation)
		b.closeInput(b.introFade)
		b.mu.Lock()
		for _, r := range b.renditions {
			r.cancel()
		}
		b.mu.Unlock()
		for {
			select {
			case result := <-b.prepared:
				if result.input != nil {
					result.input.close()
				}
			default:
				return
			}
		}
	}()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-timer.C:
		}
		now := time.Now()
		if b.idle(now) {
			return
		}
		if b.tick == 0 && b.format.LargePicture() && b.origin.Before(now) && now.Sub(b.created) < b.openingHoldBudget() {
			// The output starts with its first picture. Otherwise that one
			// stands still for as long as the 4K source took to open.
			if !b.introUntil.IsZero() {
				b.introUntil = b.introUntil.Add(now.Sub(b.origin))
			}
			b.origin = now
		}
		scheduled := b.origin.Add(b.format.FrameTime(b.tick))
		// A live input's burst spends its provider backlog, the server
		// reserve: it stops at its target lead, not at a published edge
		// that trails the encoder. File inputs allow two encoder segments of
		// headroom, but stop bursting at that bound even if publication lags.
		headroom := b.startupTarget + 2*b.segment
		if b.burstNoWait {
			headroom = b.startupTarget
		}
		b.bursting = !b.startupUntil.IsZero() && now.Before(b.startupUntil) && !b.startupOutputReady(now) && scheduled.Sub(now) < headroom
		if !b.startupUntil.IsZero() && !b.bursting {
			b.lead = max(0, min(headroom, scheduled.Sub(now)))
			if b.format.LargePicture() {
				// The burst took every picture as it came. A 4K decoder needs a
				// moment to be ahead again, or the next one is missing.
				b.lead = max(0, b.lead-250*time.Millisecond)
			}
			b.startupUntil = time.Time{}
			b.logger.Info("broadcast startup burst finished", "lead", b.lead, "elapsed", now.Sub(b.origin))
			// The burst may have armed an immediate wake for a tick that
			// is still ahead of the steady clock. Give the encoder that
			// time to drain before consuming a picture without a reservation.
			if due := scheduled.Add(-b.lead); due.After(now) {
				timer.Reset(time.Until(due))
				continue
			}
		}
		if b.bursting && scheduled.After(now.Add(headroom)) {
			timer.Reset(2 * time.Millisecond)
			continue
		}
		if !b.step(scheduled) {
			wait := 2 * time.Millisecond
			if b.waitingProgramme {
				wait = 20 * time.Millisecond
			}
			timer.Reset(wait)
			continue
		}
		if b.burstNoWait && !b.bursting && now.Sub(b.healthAt) >= liveHealthEvery {
			b.logHealth("periodic", now, scheduled)
		}
		if late := time.Since(scheduled.Add(-b.lead)); !b.bursting && late >= broadcastStallReport && time.Since(b.clockWarned) > 10*time.Second {
			b.clockWarned = time.Now()
			b.logger.Warn("broadcast frame clock late", "late", late, "schedLate", transcode.SchedulerLate(late+time.Second), "tick", b.tick, "gc", gcSummary())
		}
		b.tick++
		if b.growLead() {
			// Five percent faster ticks: the client buffers further ahead,
			// spending reserve the provider input already holds.
			b.lead += time.Second * time.Duration(b.format.FPSDen) / time.Duration(b.format.FPSNum) / 20
		}
		next := b.origin.Add(b.format.FrameTime(b.tick)).Add(-b.lead)
		delay := time.Until(next)
		if b.bursting {
			delay = 0
			if !b.burstReady {
				delay = time.Until(next.Add(-time.Second))
			}
		}
		if delay < 0 {
			delay = 0
		}
		timer.Reset(delay)
	}
}

// podExtensionUntil bounds how long a pod holds for its programme: the
// startup grace normally, the full cold wait for an output's first programme.
func (b *broadcast) podExtensionUntil(now time.Time) time.Time {
	if !b.airedProgramme && !b.coldHoldUntil.IsZero() {
		return b.coldHoldUntil
	}
	return now.Add(broadcastStartup)
}

func (b *broadcast) standbyContinuationPlan() (broadcastPlan, bool) {
	if source, ok := b.planner.(interface{ standbyPlan() (broadcastPlan, bool) }); ok {
		if standby, ok := source.standbyPlan(); ok {
			standby.id = "pod-fill-" + standby.id
			standby.failed = nil
			return standby, true
		}
	}
	return broadcastPlan{}, false
}

// acceptFrame drops ownership when a decoder returns an invalid tick.
func (b *broadcast) acceptFrame(f *transcode.RawFrame, ok bool) bool {
	if ok && validRawFrame(b.format, *f) {
		return true
	}
	f.ReleaseVideo()
	return false
}

func (b *broadcast) step(now time.Time) bool {
	b.waitingProgramme = false
	var startupPictures map[*broadcastFrameQueue]int64
	if b.bursting && now.After(time.Now()) {
		var ready bool
		startupPictures, ready = b.reserveStartupPictures()
		defer func() {
			for _, charge := range startupPictures {
				transcode.ReleaseRawLookahead(charge)
			}
		}()
		if !ready {
			return false
		}
	}
	// Slot IDs change with each airing. Sweep expired backoffs on the
	// playout clock without walking the map on every frame.
	if len(b.retry) > 0 && !now.Before(b.nextRetrySweep) {
		for id, deadline := range b.retry {
			if !now.Before(deadline) {
				delete(b.retry, id)
			}
		}
		b.nextRetrySweep = now.Add(5 * time.Second)
	}

	b.burstReady = false
	fresh := false
	previousPCM := b.lastFrame.PCM
	current, next := b.planner.plans(now)
	if b.plannedID != current.id {
		if current.programme {
			b.coldHoldUntil = now.Add(broadcastColdProgrammeWait)
			if b.airedProgramme {
				b.coldHoldFrame.ReleaseVideo()
			}
		}
		if current.programme && b.lastPodPlan.id != "" && b.plannedID != "" {
			b.closeInput(b.continuation)
			b.continuation = nil
			if standby, ok := b.standbyContinuationPlan(); ok {
				b.continuationPlan = standby
			} else {
				b.continuationPlan = b.lastPodPlan
				b.continuationPlan.id = "pod-fill-" + b.lastPodPlan.id
				b.continuationPlan.failed = nil
			}
			b.continuationUntil = b.podExtensionUntil(now)
			b.continuationFrame.ReleaseVideo()
			b.continuationFrame = b.lastPodFrame
			b.lastPodPlan = broadcastPlan{}
			b.lastPodFrame = transcode.RawFrame{}
		}
		if b.replacing != nil {
			b.closeInput(b.replacing)
			b.replacing = nil
		}
		b.plannedID = current.id
		b.freshAt = time.Time{}
		b.liveFreshAt = time.Time{}
		b.livePCM = nil
		b.liveConcealed = false
	}
	clear(b.future)
	if planner, ok := b.planner.(interface {
		prewarmPlans(time.Time) []broadcastPlan
	}); ok {
		for _, plan := range planner.prewarmPlans(now) {
			b.future[plan.id] = plan
		}
	}
	if planner, ok := b.planner.(interface{ screen(time.Time) broadcastPlan }); ok {
		b.screenPlan = planner.screen(now)
	}
	if planner, ok := b.planner.(interface{ momentScreenAt(time.Time) broadcastPlan }); ok {
		b.momentCardPlan = planner.momentScreenAt(now)
	}
	introActive := b.intro.id != "" && now.Before(b.introUntil)
	if introActive && !b.introFallback && b.introInput == nil {
		b.open(b.intro, now)
	}

	select {
	case <-b.retryRequests:
		if b.replacing != nil {
			b.closeInput(b.replacing)
			b.replacing = nil
		}
		if b.current != nil {
			b.closeInput(b.current)
			b.current = nil
		}
		if pl, ok := b.planner.(interface{ commitReplacement() }); ok {
			pl.commitReplacement()
		}
		delete(b.retry, current.id)
	default:
	}
	if b.fallback != nil && b.fallback.plan.id != b.screenPlan.id {
		b.closeInput(b.fallback)
		b.fallback = nil
	}
	if b.momentCard != nil && b.momentCard.plan.id != b.momentCardPlan.id {
		b.closeInput(b.momentCard)
		b.momentCard = nil
		b.momentCardFrame.ReleaseVideo()
		b.momentCardPending.ReleaseVideo()
		b.momentCardPending = transcode.RawFrame{}
	}
	if b.current.matchesProgramme(current) {
		b.current.plan = current
	}
	if next != nil && b.next.matchesProgramme(*next) {
		b.next.plan = *next
	}
	b.accept(now, current, next)
	if b.replacing != nil && b.replacing.plan.id != current.id {
		b.closeInput(b.replacing)
		b.replacing = nil
	}
	if b.replacing != nil {
		if len(b.replacing.frames) > 0 && (b.current == nil || len(b.current.frames) == 0) {
			b.closeInput(b.current)
			b.current = b.replacing
			b.replacing = nil
			if pl, ok := b.planner.(interface{ commitReplacement() }); ok {
				pl.commitReplacement()
			}
		} else {
			select {
			case err := <-b.replacing.errs:
				b.noteFailure(current, err, now)
				b.closeInput(b.replacing)
				b.replacing = nil
			default:
				if b.replacing.lastFrameAt.IsZero() && now.Sub(b.replacing.started) >= broadcastStartup {
					b.noteFailure(current, fmt.Errorf("decoder stalled"), now)
					b.closeInput(b.replacing)
					b.replacing = nil
				}
			}
		}
	}
	// Keep one bounded screen input prewarmed while programmes play. A stall
	// then cuts to its first frame once the picture hold expires, without
	// raster/decoder initialization on the frame clock or an intervening black frame.
	if b.fallback == nil {
		b.open(b.screenPlan, now)
	}
	if b.momentCard == nil && (b.intro.id == "" || b.airedProgramme) {
		b.open(b.momentCardPlan, now)
	}
	if b.current != nil && b.current.plan.id != current.id {
		if b.replacing != nil {
			b.closeInput(b.replacing)
			b.replacing = nil
		}
		retained := false
		for id, plan := range b.future {
			if !b.current.lastFrameAt.IsZero() && resumesBroadcastInput(b.current.plan, plan) && (b.current.policy == nil || b.current.policy.programme.Item.Key == plan.mediaKey) {
				b.closeInput(b.later[id])
				if b.next != nil && b.next.plan.id == id {
					b.closeInput(b.next)
					b.next = nil
				}
				b.current.parkedDuration.Add(int64(plan.start.Sub(b.current.plan.end)))
				b.current.source.sourceOffset += plan.sourceOffset - b.current.plan.sourceOffset
				b.current.plan = plan
				b.current.policy = plan.policy
				b.later[id] = b.current
				b.logger.Debug("broadcast programme parked for pod", "resume", id, "boundary", plan.start)
				retained = true
				break
			}
		}
		if !retained && b.current.plan.interstitial && current.programme && !b.current.lastFrameAt.IsZero() {
			b.closeInput(b.continuation)
			b.continuation = nil
			if standby, ok := b.standbyContinuationPlan(); ok {
				b.continuationPlan = standby
			} else {
				b.continuation = b.current
				b.continuationPlan = b.current.plan
				b.continuationPlan.id = "pod-fill-" + b.current.plan.id
				b.continuationPlan.failed = nil
				retained = true
			}
			b.continuationUntil = b.podExtensionUntil(now)
			b.continuationFrame.ReleaseVideo()
			b.continuationFrame = b.lastFrame.RetainVideo()
		}
		if !retained {
			b.closeInput(b.current)
		}
		b.current = nil
		b.freshAt = time.Time{}
	}
	if b.next != nil && b.next.plan.id == current.id {
		if b.replacing != nil {
			b.closeInput(b.replacing)
			b.replacing = nil
		}
		b.current = b.next
		b.next = nil
		b.current.started = now
		b.current.activateNow()
	}
	if input := b.later[current.id]; input != nil {
		if b.replacing != nil {
			b.closeInput(b.replacing)
			b.replacing = nil
		}
		b.closeInput(b.current)
		b.current = input
		delete(b.later, current.id)
		input.started = now
		input.activateNow()
	}
	if next != nil && b.next == nil {
		if input := b.later[next.id]; input != nil {
			b.next = input
			delete(b.later, next.id)
		}
	}
	for id, input := range b.later {
		if _, ok := b.future[id]; !ok {
			b.closeInput(input)
			delete(b.later, id)
		}
	}
	if b.next != nil && (next == nil || b.next.plan.id != next.id) {
		id := b.next.plan.id
		if _, upcoming := b.future[id]; upcoming && b.later[id] == nil {
			b.later[id] = b.next
		} else {
			b.closeInput(b.next)
		}
		b.next = nil
	}
	if b.current == nil || (b.current.stalledNoted && b.replacing == nil) {
		b.open(current, now)
	}
	if next != nil && next.start.Sub(now) <= broadcastLead(*next) && b.next == nil {
		b.open(*next, now)
	}
	for id, plan := range b.future {
		if (b.next == nil || b.next.plan.id != id) && b.later[id] == nil && !resumesBroadcastInput(current, plan) {
			b.open(plan, now)
		}
	}
	// Keep publishing the looping title until a programme picture is ready at
	// a segment cut. Waiting here used to stop the already-playing playlist.
	titleOpening := b.intro.element == "tonight" || b.intro.element == "upnext"
	if titleOpening && !b.airedProgramme && current.programme && !now.Before(b.introUntil) {
		boundary := b.atSegmentBoundary()
		if (!b.intro.fill && !boundary) || b.current == nil || len(b.current.frames) == 0 {
			// Pace title extensions at the live clock; only speculative ticks
			// wait, never ticks needed to finish a published segment.
			if now.After(time.Now()) {
				return false
			}
			b.introUntil = now.Add(time.Second * time.Duration(b.format.FPSDen) / time.Duration(b.format.FPSNum))
			introActive = true
			// Saved exclusive titles keep following the airing clock. Tune fill
			// retains the prepared picture so it can splice immediately.
			if !b.intro.fill && b.current != nil {
				select {
				case f := <-b.current.frames:
					b.current.took()
					f.ReleaseVideo()
				default:
				}
			}
		}
	}
	if !now.Before(b.introUntil) && b.introInput != nil {
		b.finishIntro(now)
	}
	if introActive && titleOpening && !b.intro.fill && b.introInput != nil && now.After(time.Now()) {
		if source, ok := b.introInput.decoder.(interface{ startupBurstReady() bool }); ok && !source.startupBurstReady() {
			return false
		}
	}
	// Graphics preparation never owns the clock. A missing first frame uses
	// the plate at this boundary; even the startup burst must advance through
	// a whole pod without waiting for its masters.
	frameDuration := time.Second * time.Duration(b.format.FPSDen) / time.Duration(b.format.FPSNum)
	// Non-live interstitials retain a single input decision. Live moments
	// keep their decoder: its plate can become animation at a segment cut.
	if next != nil && !next.start.After(now.Add(frameDuration)) {
		b.latchMomentInput(*next, now)
	}
	if !introActive {
		b.latchMomentInput(current, now)
	}
	// A cold title must not be spent sixteen seconds ahead of the wall clock
	// while its master is still rendering. Published output keeps flowing;
	// only speculative startup lead waits for animation preparation.
	if !b.airedProgramme && current.programme && b.momentCard != nil && now.After(time.Now()) {
		if source, ok := b.momentCard.decoder.(interface{ startupBurstReady() bool }); ok && !source.startupBurstReady() {
			return false
		}
	}
	if current.liveMoment && b.current != nil && now.After(time.Now()) {
		if source, ok := b.current.decoder.(interface{ startupBurstReady() bool }); ok && !source.startupBurstReady() {
			return false
		}
	}
	momentFallback := b.momentInputs[current.id].fallback
	samples := tickSamples(b.format, b.tick)
	frame := transcode.RawFrame{}
	defer frame.ReleaseVideo()
	mode := "screen"
	pulledSourceFrame := false
	liveProgramme := b.burstNoWait && current.programme && current.mediaKey == 0
	momentBoundary := !current.liveMoment || b.current == nil || !b.current.lastFrameAt.IsZero() ||
		b.atSegmentBoundary()
	if b.current != nil && momentBoundary && !momentFallback && (!introActive || b.intro.fill) {
		paceSrc, canPace := b.planner.(reservePaceSource)
		usePacer := canPace && b.pacer != nil && !b.bursting && !introActive && current.programme && current.mediaKey == 0 && !b.current.lastFrameAt.IsZero()
		if !usePacer {
			b.pacer.reset(b.current)
			if canPace && b.pacer != nil {
				b.pacer.syncRate(paceSrc, 1.0)
			}
			select {
			case f, ok := <-b.current.frames:
				b.current.took()
				if b.acceptFrame(&f, ok) {
					b.burstReady = true
					frame = f
					if b.current.policy != nil {
						frame.PolicyTags = []any{b.current.policy}
					}
					if introActive && b.intro.fill {
						if titleOpening || b.introFallback || (!b.introShownAt.IsZero() && now.Sub(b.introShownAt) >= time.Second) {
							b.finishIntro(now)
							introActive = false
						}
					}
					if introActive {
						frame.ReleaseVideo()
						frame = transcode.RawFrame{}
						break
					}
					pulledSourceFrame = true
					if source, ok := b.current.decoder.(interface{ Aired(transcode.RawFrame) }); ok {
						source.Aired(frame)
					}
					firstPicture := b.current.lastFrameAt.IsZero()
					if current.programme && (firstPicture || b.freshAt.IsZero()) {
						if planner, ok := b.planner.(*scheduleBroadcastPlanner); ok {
							planner.noteProgrammeDuration(current, b.current.source, now)
						}
					}
					if firstPicture && current.programme {
						b.logger.Debug("broadcast programme first aired", "input", current.id, "prepareLatency", b.current.readyAt.Sub(b.current.openedAt), "readyToAir", time.Since(b.current.readyAt), "sinceOutputStart", time.Since(b.created), "mediaTime", now.Sub(b.origin))
						if handoff, ok := b.planner.(interface {
							noteHandoff(core.RatingKey, time.Duration, time.Time)
						}); ok {
							handoff.noteHandoff(current.mediaKey, current.sourceOffset, now)
						}
					}
					if current.programme {
						b.airedProgramme = true
					}
					if current.interstitial && current.element != "offair" {
						b.lastPodPlan = current
						b.lastPodFrame.ReleaseVideo()
						b.lastPodFrame = frame.RetainVideo()
					}
					b.freshAt = now
					b.current.lastFrameAt, b.current.lastPictureAt = now, time.Now()
					fresh = true
					mode = current.id
				}
			default:
			}
		} else {
			depth, target, paceOK := paceSrc.reserveTarget()
			tempo := b.pacer.desiredTempo(depth, target, paceOK)
			b.pacer.syncRate(paceSrc, tempo)
			pullOne := func() (transcode.RawFrame, bool) {
				select {
				case f, ok := <-b.current.frames:
					b.current.took()
					if !b.acceptFrame(&f, ok) {
						return transcode.RawFrame{}, false
					}
					if b.current.policy != nil {
						f.PolicyTags = []any{b.current.policy}
					}
					return f, true
				default:
					return transcode.RawFrame{}, false
				}
			}
			if f, pulledNew, got := b.pacer.next(b.current, samples, tempo, pullOne); got {
				// The pacer pulls pictures ahead of airing them while it
				// stretches. Only a picture on air counts as aired: a reopen
				// resumes after the last aired picture, so one still in the
				// pacer when its input is replaced is decoded again, not lost.
				if pulledNew {
					if source, ok := b.current.decoder.(interface{ Aired(transcode.RawFrame) }); ok {
						source.Aired(f)
					}
				}
				b.burstReady = true
				frame = f
				pulledSourceFrame = pulledNew
				b.airedProgramme = true
				b.freshAt = now
				b.current.lastFrameAt = now
				fresh = true
				mode = current.id
			}
		}
		// A paced provider input releases media against a clock of its own.
		// Whenever that clock lags real playout the decoder runs dry while the
		// reserve sits in the tap: reopen the pace whenever the decoded buffer
		// runs low, so the decoder never starves while the ring has media.
		if b.current != nil && !b.current.lastFrameAt.IsZero() && len(b.current.frames) < b.format.FPSNum/max(1, 2*b.format.FPSDen) && time.Since(b.refillAt) >= 250*time.Millisecond {
			if source, ok := b.planner.(interface{ refillInput() }); ok {
				b.refillAt = time.Now()
				source.refillInput()
			}
		}
		if liveProgramme && !introActive && !b.current.lastFrameAt.IsZero() {
			if decoder, ok := b.current.decoder.(*providerBroadcastDecoder); ok {
				decoder.observeDecodeRate(time.Now(), b.format.FrameTime(int64(len(b.current.frames))))
			}
		}
		if fresh && b.current != nil && b.current.stalledNoted {
			b.logHealth("resume", now, time.Time{})
			b.stallSince = time.Time{}
			b.current.stalledNoted = false
			delete(b.retry, current.id)
			if b.replacing != nil {
				b.closeInput(b.replacing)
				b.replacing = nil
			}
			if pl, ok := b.planner.(interface{ abortReplacement() }); ok {
				pl.abortReplacement()
			}
		}
		if frame.Video == nil {
			select {
			case err := <-b.current.errs:
				if !b.current.stalledNoted {
					if errors.Is(err, io.EOF) && b.finishedProgramme(current, b.current, now) {
						b.retry[current.id] = current.end
					} else if errors.Is(err, io.EOF) && current.interstitial && !current.end.After(now.Add(broadcastStall)) {
						// A finite clip that runs out within the stall bridge of its
						// rounded slot ended normally: its last picture holds to the
						// boundary rather than latching the live fallback.
						b.retry[current.id] = current.end
					} else {
						b.noteFailure(current, err, now)
						if current.interstitial {
							if b.momentInputs == nil {
								b.momentInputs = map[string]broadcastMomentInput{}
							}
							b.momentInputs[current.id] = broadcastMomentInput{fallback: true, end: current.end}
							momentFallback = true
						}
					}
				}
				b.closeInput(b.current)
				b.current = nil
				if b.replacing != nil {
					b.current = b.replacing
					b.replacing = nil
				}
				if pl, ok := b.planner.(interface{ commitReplacement() }); ok {
					pl.commitReplacement()
				}
			default:
			}
		}
	}
	// A cold provider tune holds the output start, never a published tick,
	// for its first real picture: the viewer starts on the channel rather
	// than on the reconnecting screen. The probe already read those bytes.
	if frame.Video == nil && b.tick == 0 && b.coldWait > 0 && !introActive && time.Since(b.created) < b.coldWait {
		b.origin = time.Now()
		return false
	}
	// Scheduled off-air owns the opening picture just like a scheduled title.
	// Its decoder opens asynchronously: hold tick 0 briefly for that first
	// frame, then fall through to the fallback screen rather than cancelling
	// an active broadcast.
	if frame.Video == nil && b.tick == 0 && !introActive && current.element == offAirSlate && !current.end.IsZero() && time.Since(b.created) < b.openingHoldBudget() {
		return false
	}
	// A live input cannot be read ahead of its provider. Its startup burst
	// ends at the first tick without a decoded picture instead of waiting for
	// one (publication must not pause) or running a screen ahead of the clock.
	if b.burstNoWait && b.bursting && !fresh && now.After(time.Now()) {
		// A backlog decodes faster than real time but not instantly: keep
		// bursting while pictures keep arriving, end it once they pause.
		if time.Since(b.burstPicture) < 150*time.Millisecond {
			return false
		}
		b.startupUntil = time.Now()
		return false
	}
	if fresh {
		b.burstPicture = time.Now()
	}
	pictureAge := now.Sub(b.freshAt)
	if liveProgramme {
		wall := time.Now()
		if fresh {
			b.liveFreshAt = wall
		}
		if !b.liveFreshAt.IsZero() {
			pictureAge = wall.Sub(b.liveFreshAt)
		}
	}
	startupWait := broadcastStartup
	if !b.airedProgramme && current.programme {
		startupWait = broadcastColdProgrammeWait
	}
	startupExpired := b.current != nil && b.current.lastFrameAt.IsZero() && now.Sub(b.current.started) >= startupWait
	var stalledFor time.Duration
	if b.current != nil && !b.current.lastFrameAt.IsZero() {
		stalledFor = now.Sub(b.current.lastFrameAt)
		if liveProgramme {
			stalledFor = pictureAge
		} else if current.mediaKey != 0 {
			// The output's clock runs faster than real time while it starts.
			stalledFor = min(stalledFor, time.Since(b.current.lastPictureAt))
		}
	}
	stalled := stalledFor >= broadcastStall
	// An input whose own transport is reconnecting stays open behind the
	// held picture or screen: its media resumes on the same timeline without a reopen.
	if stalled && !startupExpired && b.keepStalled(stalledFor) {
		stalled = false
	}
	if frame.Video == nil && !introActive && b.current != nil && (startupExpired || stalled) {
		if stalled && !startupExpired && b.burstNoWait && current.programme && current.mediaKey == 0 {
			if !b.current.stalledNoted {
				b.current.stalledNoted = true
				b.stallSince = b.current.lastFrameAt
				b.logHealth("stall", now, time.Time{})
				b.noteFailure(current, fmt.Errorf("decoder stalled"), now)
			}
		} else {
			b.noteFailure(current, fmt.Errorf("decoder stalled"), now)
			b.closeInput(b.current)
			b.current = nil
			if pl, ok := b.planner.(interface{ commitReplacement() }); ok {
				pl.commitReplacement()
			}
		}
	}
	// Ahead-of-clock production may wait for its input. A due tick must keep
	// the live fallback flowing even when resolution has not produced a frame;
	// otherwise a missing source can prevent an opening segment from finishing.
	// A cold decoder with no first picture must not halt the startup cushion
	// after the ident ends: keep encoding the ready live fallback while it warms.
	// An exhausted file's final picture still bridges its rounded slot duration.
	coldWaiting := b.current != nil && b.current.lastFrameAt.IsZero() && !b.current.openedAt.IsZero() && time.Since(b.current.openedAt) >= 250*time.Millisecond
	if b.bursting && now.After(time.Now()) && frame.Video == nil && !introActive && b.current != nil && !coldWaiting && !momentFallback {
		return false
	}
	concealLive := false
	havePicture := !b.freshAt.IsZero() || liveProgramme && !b.liveFreshAt.IsZero()
	if frame.Video == nil && !introActive && havePicture && (pictureAge < b.holdStalled() || current.programme && current.mediaKey != 0 && pictureAge < filmHold) {
		frame.SetVideoFrom(b.lastFrame)
		frame.PolicyTags = b.lastFrame.PolicyTags
		mode = "hold"
		if liveProgramme && pictureAge <= liveAudioBridge && len(b.livePCM) > 0 {
			// Keep the programme on air through a missed tick. Its real PCM
			// stays queued in the decoder or pacer for the next tick.
			frame.PCM = b.livePCM
			mode = current.id
			concealLive = true
		} else if current.interstitial && b.mode == current.id {
			// A late graphics frame repeats this moment's own picture.
			// Keep the same element and audio transition across that tick.
			mode = current.id
		}
	}
	if fresh || !current.programme || !now.Before(b.continuationUntil) {
		b.closeInput(b.continuation)
		b.continuation = nil
		b.continuationPlan = broadcastPlan{}
		b.continuationFrame.ReleaseVideo()
		b.continuationFrame = transcode.RawFrame{}
	} else if frame.Video == nil && b.continuationPlan.id != "" {
		if b.continuation != nil {
			select {
			case f, ok := <-b.continuation.frames:
				b.continuation.took()
				if b.acceptFrame(&f, ok) {
					b.continuationFrame.ReleaseVideo()
					b.continuationFrame = f.RetainVideo()
					frame = f
				} else {
					b.closeInput(b.continuation)
					b.continuation = nil
				}
			default:
			}
		}
		if b.continuation == nil {
			b.open(b.continuationPlan, now)
		}
		if frame.Video == nil {
			frame.SetVideoFrom(b.continuationFrame)
		}
		mode = "pod-extension"
	}
	if frame.Video == nil && introActive && !b.introFallback && b.introInput != nil {
		boundary := b.atSegmentBoundary()
		if b.introPending.Video != nil {
			if boundary {
				frame = b.introPending
				b.introPending = transcode.RawFrame{}
			}
		} else {
			select {
			case f, ok := <-b.introInput.frames:
				b.introInput.took()
				if b.acceptFrame(&f, ok) {
					if f.GraphicsTransition && !boundary {
						b.introPending = f
					} else {
						frame = f
					}
				}
			default:
			}
		}
		if frame.Video == nil && b.tick > 0 {
			frame.SetVideoFrom(b.lastFrame)
		}
		if frame.Video != nil {
			mode = "intro"
			if b.introShownAt.IsZero() {
				b.introShownAt = now
			}
		}
	}

	// A cold tune-in never reaches the screen before its first programme:
	// the styled screen card is the look's off-air scene. Hold the opening
	// look (the live ident plate, or the last opening picture) until the
	// programme airs or the cold bound expires. A scheduled off-air
	// element is not a programme, so it still airs as itself. Providers
	// without an opening title use their prewarmed signal screen instead.
	if frame.Video == nil && !introActive && current.programme && (b.momentCardPlan.id != "" || b.coldHoldFrame.Video != nil) && now.Before(b.coldHoldUntil) {
		if b.momentCard != nil {
			boundary := b.atSegmentBoundary()
			if b.momentCardPending.Video != nil {
				if boundary {
					frame = b.momentCardPending
					b.momentCardPending = transcode.RawFrame{}
					b.momentCardFrame.SetVideoFrom(frame)
				}
			} else {
				select {
				case f, ok := <-b.momentCard.frames:
					b.momentCard.took()
					if b.acceptFrame(&f, ok) {
						if f.GraphicsTransition && !boundary {
							b.momentCardPending = f
						} else {
							frame = f
							b.momentCardFrame.SetVideoFrom(f)
						}
					}
				default:
				}
			}
		}
		if frame.Video == nil && b.coldHoldFrame.Video != nil {
			frame.SetVideoFrom(b.coldHoldFrame)
		}
		if frame.Video == nil && b.momentCardFrame.Video != nil {
			frame.SetVideoFrom(b.momentCardFrame)
		}
		if frame.Video == nil && b.tick == 0 && time.Since(b.created) < b.openingHoldBudget() {
			// Wait for the prepared opening title while inside the bounded
			// opening hold; fall through to the signal screen if it never arrives
			// rather than cancelling the broadcast out from under active viewers.
			return false
		}
		if frame.Video != nil {
			mode = "cold-hold"
			b.burstReady = true
		}
	}
	if (momentFallback || (current.liveMoment && frame.Video == nil)) && !introActive && b.momentCardPlan.id != "" {
		// A cold tune may land inside a missing moment. Wait for its own
		// prewarmed plate before the first picture instead of briefly airing
		// a faster generic source-error screen.
		frame.ReleaseVideo()
		frame = transcode.RawFrame{}
		frame.SetVideoFrom(b.momentCardFrame)
		if b.momentCard != nil {
			select {
			case f, ok := <-b.momentCard.frames:
				b.momentCard.took()
				if b.acceptFrame(&f, ok) {
					frame.ReleaseVideo()
					frame = f
					b.momentCardFrame.SetVideoFrom(f)
				}
			default:
			}
		}
		if frame.Video == nil {
			if b.tick == 0 && time.Since(b.created) < b.openingHoldBudget() {
				return false
			}
			frame.SetVideoFrom(b.lastFrame)
			frame.PolicyTags = b.lastFrame.PolicyTags
			if frame.Video == nil {
				frame.Video = b.black
			}
		}
		if current.liveMoment && !momentFallback {
			mode = current.id
		}
		b.burstReady = true
	}
	if frame.Video == nil && !introActive && current.programme {
		if provider, ok := b.planner.(interface{ canShowReconnect(time.Duration) bool }); ok && !provider.canShowReconnect(b.segment) {
			if b.tick == 0 && b.lastFrame.Video == nil {
				return false
			}
			frame.SetVideoFrom(b.lastFrame)
			frame.PolicyTags = b.lastFrame.PolicyTags
			if frame.Video == nil {
				frame.Video = b.black
			}
			mode = "hold"
		}
	}
	if frame.Video == nil {
		// Give an already cached welcome a bounded chance to decode its first
		// picture. If it misses the hold window, fall through to the signal
		// screen rather than cancelling the broadcast.
		if b.tick == 0 && introActive && !b.introFallback && time.Since(b.created) < b.openingHoldBudget() {
			return false
		}
		if b.fallback == nil {
			b.open(b.screenPlan, now)
		} else {
			select {
			case f, ok := <-b.fallback.frames:
				b.fallback.took()
				if b.acceptFrame(&f, ok) {
					frame = f
					if introActive {
						b.introFallback = true
						b.closeInput(b.introInput)
						b.introInput = nil
					}
				}
			default:
			}
			select {
			case err := <-b.fallback.errs:
				b.noteFailure(b.screenPlan, err, now)
				b.closeInput(b.fallback)
				b.fallback = nil
			default:
			}
		}
		if b.bursting && now.After(time.Now()) && frame.Video == nil {
			return false
		}
		if frame.Video == nil {
			if b.tick == 0 && time.Since(b.origin) < time.Second {
				return false
			}
			frame.SetVideoFrom(b.lastFrame)
			frame.PolicyTags = b.lastFrame.PolicyTags
			if frame.Video == nil {
				frame = transcode.RawFrame{Video: b.black}
			}
		}
	}
	if momentFallback && !introActive {
		mode = "fallback/" + current.id
	}
	liveHoldCut := liveProgramme && ((b.mode == current.id && mode == "hold") || (b.mode == "hold" && mode == current.id))
	isHoldMode := mode == "hold" || mode == "pod-extension" || mode == "cold-hold" || (mode == "screen" && current.programme)
	if isHoldMode {
		if b.holdSince.IsZero() {
			b.holdSince = now
			b.holdMode = mode
		}
		// Keep WSOLA lookahead intact while holding the same live input so
		// zero buffered frames are discarded across a hold; reset only when
		// leaving the held picture (for example, to screen) or when current is nil.
		if mode != "hold" || b.current == nil {
			b.pacer.reset(b.current)
		}
		// A hold never schedules frames to be dropped afterwards: dropping
		// several decoded frames per output tick to "rejoin" played as a
		// visible fast-forward with broken audio. The channel simply resumes
		// from its next frame, a little further behind the provider.
	} else if !b.holdSince.IsZero() {
		if dur := now.Sub(b.holdSince); dur > 0 {
			if holder, ok := b.planner.(interface{ noteHold(string, time.Duration) }); ok {
				holder.noteHold(b.holdMode, dur)
			}
		}
		b.holdSince = time.Time{}
		b.holdMode = ""
	}
	// PCM follows the output tick, including fractional frame rates. Never let a
	// malformed decoder chunk shift every subsequent audio timestamp.
	pcm := make([]byte, samples*b.format.Channels*2)
	copied := copy(pcm, frame.PCM)
	width := b.format.Channels * 2
	if concealLive || (liveProgramme && fresh && len(pcm)-copied == width) {
		// At fractional rates decoder and output ticks can differ by one
		// sample, especially after a splice restarts the decoder's phase.
		for at := copied; copied >= width && at < len(pcm); at += width {
			copy(pcm[at:], pcm[copied-width:copied])
		}
	}
	frame.PCM = pcm
	cut := mode != b.mode
	if cut {
		element := current.element
		if mode == "pod-extension" {
			element = b.continuationPlan.element
		} else if mode == "intro" {
			element = b.intro.element
			if element == "" {
				element = "ident"
			}
		} else if mode == "screen" {
			element = b.screenPlan.element
			if element == "" {
				element = "screen"
			}
		} else if mode == "cold-hold" {
			element = "ident"
		} else if mode == "hold" {
			element = "hold"
		} else if element == "" && current.programme {
			element = "programme"
		}
		transition := "cut"
		if b.introFade != nil {
			transition = "crossfade"
		}
		b.logger.Debug("broadcast output switched", "element", element, "fallback", momentFallback, "transition", transition, "from", b.mode, "input", mode, "tick", b.tick, "scheduledAt", now, "clockLag", time.Since(now))
		b.mode = mode
	}
	shortFade := concealLive || b.liveConcealed || liveHoldCut
	if b.introFade == nil && (cut || shortFade) {
		b.fade.start(previousPCM, b.format)
		if shortFade {
			// Smooth the joins of the repeat and the return to decoded PCM.
			b.fade.total = b.format.SampleRate * 5 / 1000
		}
	}
	b.liveConcealed = concealLive
	b.fade.apply(frame.PCM, b.format.Channels)
	// Next transfers an exclusively owned video buffer. Composite a fresh frame
	// once in place, then publish it immutably to all renditions. A stalled input
	// or stretched cadence tick reuses that completed picture without re-blending.
	if pulledSourceFrame && b.current != nil && b.current.overlays != nil {
		frame.MakeVideoWritable(false)
		b.current.overlays.blend(frame.Video, b.format, now, current.start, current.end)
	}
	frame.PolicyTags = mergeBroadcastTags(frame.PolicyTags, []any{current.policy})
	b.blendIntro(now, &frame, fresh)
	if liveProgramme && fresh {
		b.livePCM = frame.PCM
	}
	// Start rendering the first screen immediately while resolution is pending,
	// while a quick decoder gets its first picture. If that cold preparation
	// takes longer, the ready live screen must fill the playable cushion too;
	// otherwise the ident can leave an already-playing client at a bare edge.
	b.burstReady = b.burstReady || (introActive && (!b.intro.fill || titleOpening)) || (mode == "screen" && frame.Video != nil && time.Since(b.origin) >= 250*time.Millisecond)
	frame.OutputTime = now
	if !b.airedProgramme && mode != "screen" && frame.Video != nil {
		b.coldHoldFrame.SetVideoFrom(frame)
	}
	b.lastFrame.ReleaseVideo()
	b.lastFrame = frame.RetainVideo()
	cycle := tickCycle(b.format)
	b.mu.Lock()
	for id, r := range b.renditions {
		if !r.started {
			// A new encoder counts its own ticks from zero and expects tick k
			// to carry tickSamples(k) of PCM. At 30000/1001 or 60000/1001 that
			// size varies within a cycle, so a rendition joining a running
			// output starts on a tick in phase with tick zero.
			if b.tick%cycle != 0 {
				continue
			}
			r.started = true
		}
		slow := false
		// Priming speed is not sustainable throughput. Startup already bounds
		// speculative queue depth; due ticks still degrade at real backlog.
		if encoder, ok := r.encoder.(interface{ RealtimeSpeed() float64 }); ok && !b.bursting {
			speed := encoder.RealtimeSpeed()
			slow = speed > 0 && speed < 0.98
		}
		// A provider output well ahead of the wall clock can let a stalled
		// encoder fall behind for most of that lead before its client runs
		// dry: degrading pictures for a short hiccup is the visible choice.
		if b.burstNoWait {
			r.queue.setTolerance(int(max(0, b.lead-2*time.Second) * time.Duration(b.format.FPSNum) / time.Duration(b.format.FPSDen) / time.Second))
		}
		charge := startupPictures[r.queue]
		delete(startupPictures, r.queue)
		changed, repeating, pending := r.queue.pushReserved(frame, cut, slow, charge, b.bursting)
		if changed {
			b.logger.Info("broadcast encoder video cadence changed", "rendition", id, "repeating", repeating, "pendingTicks", pending, "tick", b.tick)
		}
		if b.tick%300 == 0 || (b.bursting && b.tick%30 == 0) {
			progress := ""
			if source, ok := r.encoder.(interface{ Diagnostics() string }); ok {
				progress = source.Diagnostics()
			}
			b.logger.Debug("broadcast encoder progress", "rendition", id, "inputTick", b.tick, "pendingTicks", pending, "repeating", repeating, "encoder", progress)
		}
	}
	b.mu.Unlock()
	b.lastFresh = fresh
	return true
}

// broadcastInputFree is how many decoded pictures an input holds outside the
// lookahead budget, so it always makes progress.
const broadcastInputFree = 2

func newBroadcastInput(parent context.Context, plan broadcastPlan, d transcode.Decoder, release func(), format transcode.RawFormat) *broadcastInput {
	return newSharedBroadcastInput(parent, plan, d, release, format, nil)
}

// newSharedBroadcastInput sizes a programme's decoded lookahead from its
// output's share of the budget: the channel holds up to three seconds, but
// the decoder only works ahead as far as the share allows at each picture.
// Short graphics inputs keep a small fixed depth.
func newSharedBroadcastInput(parent context.Context, plan broadcastPlan, d transcode.Decoder, release func(), format transcode.RawFormat, share *transcode.RawShare) *broadcastInput {
	ctx, cancel := context.WithCancel(parent)
	capacity := 8
	if plan.programme {
		capacity = max(capacity, 3*format.FPSNum/format.FPSDen)
	}
	if format.LargePicture() {
		capacity = min(capacity, largeProgrammePictures)
		if !plan.programme {
			capacity = min(capacity, largeOtherPictures)
		}
	}
	var frames chan transcode.RawFrame
	var elastic *transcode.RawElastic
	var releaseLookahead func()
	if plan.programme && share != nil {
		frames = make(chan transcode.RawFrame, capacity)
		elastic = share.Elastic(rawPictureBytes(format), broadcastInputFree, capacity, func() int { return len(frames) })
		releaseLookahead = elastic.Close
	} else {
		depth, releaseDepth := transcode.ReserveRawLookahead(format, broadcastInputFree, capacity)
		frames, releaseLookahead = make(chan transcode.RawFrame, depth), releaseDepth
	}
	input := &broadcastInput{ctx: ctx, cancel: cancel, decoder: d, release: release, plan: plan, frames: frames, elastic: elastic, errs: make(chan error, 1), activate: make(chan struct{}), releaseLookahead: releaseLookahead}
	if decoder, ok := d.(*overlayDecoder); ok {
		input.source = decoder.source
		input.policy = decoder.policy
		input.overlays = decoder.overlays
		input.wallStart = decoder.wallStart
		input.fpsNum = decoder.format.FPSNum
		input.fpsDen = decoder.format.FPSDen
		switch {
		case plan.mediaKey != 0 && format.LargePicture():
			input.mostLate = broadcastMostLate
		case decoder.reducedUHD:
			input.mostLate = reducedMostLate
		}
	}
	return input
}

func (b *broadcast) holdStalled() time.Duration {
	if source, ok := b.planner.(interface{ holdStalled() time.Duration }); ok {
		if d := source.holdStalled(); d > 0 {
			return d
		}
	}
	return broadcastStall
}

func (b *broadcast) keepStalled(stalledFor time.Duration) bool {
	source, ok := b.planner.(interface{ keepStalled(time.Duration) bool })
	return ok && source.keepStalled(stalledFor)
}

func (b *broadcast) requestRetry() {
	select {
	case b.retryRequests <- struct{}{}:
	default:
	}
}

func (b *broadcast) latchMomentInput(plan broadcastPlan, now time.Time) {
	if !plan.interstitial || plan.liveMoment {
		return
	}
	if _, decided := b.momentInputs[plan.id]; decided {
		return
	}
	input := b.current
	if input == nil || input.plan.id != plan.id {
		input = b.next
	}
	if input == nil || input.plan.id != plan.id {
		input = b.later[plan.id]
	}
	ready := input != nil && len(input.frames) > 0 && !plan.fallback
	if b.momentInputs == nil {
		b.momentInputs = map[string]broadcastMomentInput{}
	}
	b.momentInputs[plan.id] = broadcastMomentInput{fallback: !ready, end: plan.end}
	for id, decision := range b.momentInputs {
		if decision.end.Before(now) {
			delete(b.momentInputs, id)
		}
	}
	if !ready {
		b.closeInput(input)
		b.logger.Debug("broadcast moment live fallback selected", "input", plan.id, "element", plan.element, "boundary", plan.start, "decisionAt", now)
	}
}

// rawPictureBytes is one raw picture's full size, as the lookahead budget counts it.
func rawPictureBytes(f transcode.RawFormat) int64 {
	return int64(f.Width) * int64(f.Height) * 3 / 2
}

// Reserve before consuming an input tick so speculative production waits for
// the encoder when the shared picture budget fills. Due ticks keep their usual
// cadence and audio under encoder pressure. Speculative burst pictures pay
// with optional charges, never with a queue's guaranteed slots, and a due
// burst tick never takes the last slot (pushReserved), so the burst cannot
// spend the room the first steady tick after it needs.
func (b *broadcast) reserveStartupPictures() (map[*broadcastFrameQueue]int64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var reservations map[*broadcastFrameQueue]int64
	pictureBytes := rawPictureBytes(b.format)
	limit := max(1, b.format.FPSNum/b.format.FPSDen/2)
	for _, r := range b.renditions {
		r.queue.mu.Lock()
		pending := len(r.queue.frames) - r.queue.head
		r.queue.mu.Unlock()
		// A startup speed sample includes encoder priming and is not a
		// sustainable throughput measurement. Pace the burst before queue
		// pressure can reduce pictures; hosts without burst margin simply
		// retain the smaller lead at the bounded startup deadline.
		if pending >= limit {
			return reservations, false
		}
		if pending >= broadcastPictureHandoff {
			if !transcode.TryRawLookahead(pictureBytes) {
				return reservations, false
			}
			if reservations == nil {
				reservations = make(map[*broadcastFrameQueue]int64)
			}
			reservations[r.queue] = pictureBytes
		}
	}
	return reservations, true
}

// The startup cushion is measured at the published edge, not at the producer
// queue. Encoder priming and queued raw ticks are not playable client media.
func (b *broadcast) startupOutputReady(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.renditions) == 0 {
		return false
	}
	for _, r := range b.renditions {
		last, ok := r.encoder.Segments().Latest()
		if !ok || last.Start.Add(last.Duration).Before(now.Add(b.startupTarget)) {
			return false
		}
	}
	return true
}

// Only consecutive slices of the same media can share a decoder. Repeated
// episodes beginning at offset zero still receive a fresh input.
func resumesBroadcastInput(previous, next broadcastPlan) bool {
	return previous.programme && next.programme && previous.mediaKey != 0 && previous.mediaKey == next.mediaKey && next.sourceOffset > 0 && !next.start.Before(previous.end) && next.sourceOffset == previous.sourceOffset+previous.end.Sub(previous.start)
}

func broadcastLead(p broadcastPlan) time.Duration {
	if p.programme {
		return programmePrewarm
	}
	return broadcastPrewarm
}

// A prepared stand-in already owns this slot; a guide update must not reopen it.
func (in *broadcastInput) matchesProgramme(plan broadcastPlan) bool {
	return in != nil && in.policy != nil && plan.programme && in.plan.start.Equal(plan.start) && in.policy.programme.Item.Key == plan.mediaKey && in.policy.programme.sourceOffset == plan.sourceOffset
}
