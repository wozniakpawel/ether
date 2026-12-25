package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	hardwareQueueWait = 2 * time.Second
	hardwareCooldown  = 15 * time.Second
	// Units are half a 1080p 8-bit encode. A UHD 8-bit encode occupies
	// the integrated budget and Main10 uses twice the units per pixel.
	integratedEncodeBudget = 8
	discreteEncodeBudget   = 16
)

// Keep the existing playback capacity classification across protocol adapters.
var errHardwareCapacity = fmt.Errorf("graphics processor busy: %w", ErrTooManyTranscodes)
var errVAAPIUHDDecodeBusy = fmt.Errorf("UHD VA-API decoder busy: %w", errHardwareCapacity)
var errHardwareCoolingDown = fmt.Errorf("graphics processor recovering after a failure: %w", errHardwareCapacity)

type hardwareLoad struct {
	width, height int
	tenBit        bool
	amdUHDDecode  bool
	// Speed is an isolated, measured real-time multiple for this route. It
	// can tighten the ceiling but cannot prove higher concurrent throughput.
	speed float64
}

func (s runSpec) hardwareLoad() hardwareLoad {
	v := s.Info.Video()
	if v == nil {
		return hardwareLoad{}
	}
	pic := planPicture(s, v, s.Decision.VideoCodec)
	w, h := pic.w, pic.h
	if s.Target != nil {
		w, h = s.Target.width, s.Target.height
	}
	load := hardwareLoad{width: w, height: h, tenBit: pic.tenBit}
	load.amdUHDDecode = !s.SoftwareDecode && s.Decision.EncodesVideo(s.Info) && s.Features.amdVAAPIUHDHEVC(s.Accel, v)
	// CPU tone-map speed represents the entire hybrid pipeline and can
	// be limited by software decode or filters. Its CPU admission is
	// tracked separately. Charge its VAAPI encode by output pixels.
	if tone := s.vaapiToneDecision; tone != nil && tone.Route == "gpu" {
		load.speed = tone.GPU
	}
	return load
}

func (l hardwareLoad) weight(budget int) int {
	if l.width <= 0 || l.height <= 0 {
		return budget
	}
	pixels := float64(l.width) * float64(l.height)
	units := 2 * pixels / (1920 * 1080)
	if l.tenBit {
		units *= 2
	}
	if l.speed > 0 {
		units = max(units, float64(budget)/max(1, math.Floor(l.speed)))
	}
	return int(min(float64(budget), max(1, math.Ceil(units))))
}

// hardwareCommand recognizes the final encoder arguments, including probes.
// Pure copies and decode-only workers have no video encoder to charge.
// A managed UHD VA-API decoder can still reserve the device decode slot.
func hardwareCommand(c Command) (device string, budget, weight int) {
	var backend, renderNode, adapter string
	streams := 0
	if c.hardwareBackend != "" {
		backend, streams = c.hardwareBackend, 1
	}
	for i := 0; i+1 < len(c.Args); i++ {
		value := c.Args[i+1]
		switch arg := c.Args[i]; {
		case arg == "-c:v" || strings.HasPrefix(arg, "-c:v:"):
			if name := hardwareVideoBackend(value); name != "" {
				backend = name
				streams++
			}
		case arg == "-vaapi_device" || arg == "-qsv_device":
			if absDevicePath(value) {
				renderNode = value
			}
		case arg == "-init_hw_device":
			if _, path, ok := strings.Cut(value, ":"); ok && absDevicePath(path) {
				renderNode, _, _ = strings.Cut(path, ",")
			}
		case arg == "-gpu":
			adapter = value
		}
	}
	if streams == 0 && c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args) {
		backend = AccelVAAPI
	}

	switch backend {
	case AccelVAAPI, AccelQSV, AccelAMF:
		budget = integratedEncodeBudget
		if renderNode == "" && (backend == AccelVAAPI || backend == AccelQSV && c.hardwareDevice != "") {
			renderNode = c.hardwareDevice
			if renderNode == "" {
				renderNode = DefaultVAAPIDevice
			}
		}
		device = backend + ":default"
	case AccelNVENC:
		budget = discreteEncodeBudget
		if adapter == "" {
			adapter = nvencDevice(core.HWAccel{Name: backend, Device: c.hardwareDevice})
		}
		if adapter == "" || adapter == "any" || adapter == "-1" {
			adapter = "0"
		}
		device = backend + ":" + adapter
	case AccelVideoToolbox:
		budget, device = discreteEncodeBudget, backend+":default"
	default:
		return "", 0, 0
	}
	if renderNode != "" {
		device = filepath.Clean(renderNode)
		if path, err := filepath.EvalSymlinks(device); err == nil {
			device = path
		}
		// cardN and renderDN aliases can name the same physical device.
		if path, err := filepath.EvalSymlinks(filepath.Join("/sys/class/drm", filepath.Base(device), "device")); err == nil {
			device = path
		}
	}
	if c.hardwareDecodeOnly {
		return device, budget, 0
	}
	return device, budget, streams * c.hardwareLoad.weight(budget)
}

// Scope playback IDs to the Manager. Probes and other standalone commands
// have independent reservations even when they use the same device.
type hardwareOwner struct {
	manager *Manager
	session string
}

type hardwareSlotKey struct {
	owner      hardwareOwner
	standalone *hardwareReservation
}

type hardwareDeviceState struct {
	used  int
	until time.Time
	slots map[hardwareSlotKey]map[*hardwareReservation]struct{}
}

type hardwareUsage struct {
	ownSlots, otherSlots   int
	ownWeight, otherWeight int
	briefWeight            int // the part of otherWeight that is free in a moment
	otherUHDDecode         bool
}

func (s *hardwareDeviceState) usage(key hardwareSlotKey) hardwareUsage {
	var usage hardwareUsage
	if s == nil {
		return usage
	}
	for slot, claims := range s.slots {
		var weight int
		var decode bool
		brief := true
		for claim := range claims {
			brief = brief && claim.brief
			weight = max(weight, claim.weight)
			decode = decode || claim.uhdDecode
		}
		if slot == key {
			usage.ownSlots++
			usage.ownWeight = weight
		} else {
			usage.otherSlots++
			usage.otherWeight += weight
			if brief {
				usage.briefWeight += weight
			}
			usage.otherUHDDecode = usage.otherUHDDecode || decode
		}
	}
	return usage
}

func (u hardwareUsage) refusal(budget, weight int, uhdDecode bool) error {
	if uhdDecode && u.otherUHDDecode {
		return errVAAPIUHDDecodeBusy
	}
	if u.otherWeight+max(u.ownWeight, weight) > budget {
		return errHardwareCapacity
	}
	return nil
}

// onlyBrief reports that nothing but short jobs stands in the way of weight.
func (u hardwareUsage) onlyBrief(budget, weight int, uhdDecode bool) bool {
	u.otherWeight -= u.briefWeight
	return u.refusal(budget, weight, uhdDecode) == nil
}

func (u hardwareUsage) logDecision(log *slog.Logger, owner hardwareOwner, device string, budget, weight int, err error) {
	if log != nil && owner.session != "" {
		log.Info("GPU capacity decision", "session", owner.session, "device", device,
			"sessionSlots", u.ownSlots, "otherSlots", u.otherSlots,
			"sessionUnits", u.ownWeight, "otherUnits", u.otherWeight, "requestedUnits", weight,
			"limitUnits", budget, "admitted", err == nil, "reason", err)
	}
}

type hardwareCapacity struct {
	mu      sync.Mutex
	devices map[string]*hardwareDeviceState
	changed chan struct{}
}

var hostHardwareCapacity hardwareCapacity

type hardwareReservation struct {
	gate      *hardwareCapacity
	state     *hardwareDeviceState
	device    string
	key       hardwareSlotKey
	weight    int
	uhdDecode bool
	brief     bool // a check or a title card, over in a moment
	log       *slog.Logger
	borrowed  int  // processes using this claim
	released  bool // the session gave up its claim
	route     hardwareRoute
}

func (c Command) hardwareSlot(device string) hardwareSlotKey {
	if held := c.hardwareReservation; held != nil && held.device == device {
		return held.key
	}
	return hardwareSlotKey{owner: c.hardwareOwner}
}

func (g *hardwareCapacity) otherLoad(device string, c Command) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.devices[device].usage(c.hardwareSlot(device)).otherWeight
}

// A device cooling down after a failure is unavailable even when idle.
// Only healthy devices with no room contribute to a capacity refusal.
type hardwareDenial struct {
	device         string
	budget, weight int
	usage          hardwareUsage
	cause          error
}

func (d hardwareDenial) String() string {
	return fmt.Sprintf("%s (%s), %d of %d in use, %d needed", d.device, d.cause,
		d.usage.otherWeight+d.usage.ownWeight, d.budget, d.weight)
}

func (g *hardwareCapacity) availability(c Command, log *slog.Logger) (available, contended bool) {
	denial := g.denial(c, log)
	return denial == nil, denial != nil && denial.cause != errHardwareCoolingDown
}

func (g *hardwareCapacity) denial(c Command, log *slog.Logger) *hardwareDenial {
	device, budget, weight := hardwareCommand(c)
	if budget == 0 {
		return nil
	}
	g.mu.Lock()
	st := g.devices[device]
	key := c.hardwareSlot(device)
	usage := st.usage(key)
	err := usage.refusal(budget, weight, c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args))
	if st != nil && time.Now().Before(st.until) {
		err = errHardwareCoolingDown
	}
	g.mu.Unlock()
	if err != nil {
		usage.logDecision(log, key.owner, device, budget, weight, err)
		return &hardwareDenial{device: device, budget: budget, weight: weight, usage: usage, cause: err}
	}
	return nil
}

func (g *hardwareCapacity) acquire(ctx context.Context, c Command, log *slog.Logger) (*hardwareReservation, error) {
	device, budget, weight := hardwareCommand(c)
	if budget == 0 {
		return nil, nil
	}
	uhdDecode := c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args)
	queueLimit := hardwareQueueWait
	if c.hardwareProbe {
		// A busy device must not be mistaken for a missing encoder when
		// another Manager initializes or checks a supported profile.
		queueLimit = hardwareTestLimit(ctx, 20*time.Second)
	}
	afterBrief := time.Until(c.hardwareAfterBrief)
	if afterBrief > 0 {
		queueLimit = min(queueLimit, afterBrief)
	}
	wait, cancel := context.WithTimeout(ctx, queueLimit)
	defer cancel()
	queued := false
	for {
		g.mu.Lock()
		if err := wait.Err(); err != nil {
			g.mu.Unlock()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			log.Info("Graphics processor stayed busy", "device", device, "requested", weight, "limit", budget)
			return nil, errHardwareCapacity
		}
		if g.devices == nil {
			g.devices = make(map[string]*hardwareDeviceState)
		}
		state := g.devices[device]
		if state == nil {
			state = &hardwareDeviceState{}
			g.devices[device] = state
		}
		cooling := time.Until(state.until)
		used := state.used
		key := hardwareSlotKey{owner: c.hardwareOwner}
		usage := state.usage(key)
		// Concurrent UHD VA-API inputs from different viewers can hang VCN
		// even when their downscaled outputs fit the encode budget.
		refusal := usage.refusal(budget, weight, uhdDecode)
		if cooling > 0 && c.hardwareTry {
			refusal = errHardwareCoolingDown
		}
		if cooling <= 0 && refusal == nil {
			res := &hardwareReservation{gate: g, state: state, device: device, key: key, weight: weight, uhdDecode: uhdDecode, brief: c.hardwareBrief || c.hardwareProbe, log: log}
			if key.owner.session == "" {
				res.key = hardwareSlotKey{standalone: res}
			}
			if state.slots == nil {
				state.slots = make(map[hardwareSlotKey]map[*hardwareReservation]struct{})
			}
			if state.slots[res.key] == nil {
				state.slots[res.key] = make(map[*hardwareReservation]struct{})
			}
			state.slots[res.key][res] = struct{}{}
			state.used = usage.otherWeight + max(usage.ownWeight, weight)
			g.mu.Unlock()
			usage.logDecision(log, key.owner, device, budget, weight, nil)
			return res, nil
		}
		waits := !c.hardwareTry || afterBrief > 0 && refusal == errHardwareCapacity && usage.onlyBrief(budget, weight, uhdDecode)
		if !waits || refusal == errVAAPIUHDDecodeBusy {
			g.mu.Unlock()
			usage.logDecision(log, key.owner, device, budget, weight, refusal)
			return nil, refusal
		}
		if g.changed == nil {
			g.changed = make(chan struct{})
		}
		changed := g.changed
		g.mu.Unlock()
		if !queued {
			log.Info("Waiting for the graphics processor", "device", device, "requested", weight, "running", used, "limit", budget, "coolingDown", cooling > 0)
			queued = true
		}
		if weight > budget || cooling >= queueLimit {
			return nil, errHardwareCapacity
		}
		waitForHardware(wait, changed, cooling)
	}
}

func waitForHardware(ctx context.Context, changed <-chan struct{}, cooling time.Duration) {
	var ready <-chan time.Time
	if cooling > 0 {
		timer := time.NewTimer(cooling)
		defer timer.Stop()
		ready = timer.C
	}
	select {
	case <-ctx.Done():
	case <-changed:
	case <-ready:
	}
}

func (r *hardwareReservation) coolDown() {
	r.gate.mu.Lock()
	r.state.until = time.Now().Add(hardwareCooldown)
	r.gate.mu.Unlock()
	r.log.Warn("Graphics processor paused after a conversion failed", "device", r.device, "retryAfter", hardwareCooldown)
}

func (r *hardwareReservation) release() {
	if r == nil {
		return
	}
	g := r.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.released {
		return
	}
	r.released = true
	if r.borrowed == 0 {
		r.unchargeLocked()
	}
}

func (r *hardwareReservation) refusalLocked(c Command, device string, budget, weight int, usage hardwareUsage) error {
	if time.Now().Before(r.state.until) {
		return errHardwareCoolingDown
	}
	if r.device != device || r.released || (r.borrowed != 0 && r.key.owner.session == "") {
		return errHardwareCapacity
	}
	return usage.refusal(budget, weight, c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args))
}

func (r *hardwareReservation) borrow(c Command) error {
	device, budget, weight := hardwareCommand(c)
	r.gate.mu.Lock()
	usage := r.state.usage(r.key)
	err := r.refusalLocked(c, device, budget, weight, usage)
	if err == nil {
		r.extendLocked(c, weight, usage)
		r.borrowed++
	}
	r.gate.mu.Unlock()
	usage.logDecision(r.log, r.key.owner, device, budget, weight, err)
	return err
}

// Keep the stronger claim when a shorter opening or a smaller rung borrows it.
func (r *hardwareReservation) extendLocked(c Command, weight int, usage hardwareUsage) {
	r.weight = max(r.weight, weight)
	r.uhdDecode = r.uhdDecode || (c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args))
	r.state.used = usage.otherWeight + max(usage.ownWeight, weight)
}

func (r *hardwareReservation) returnBorrowed() {
	r.gate.mu.Lock()
	defer r.gate.mu.Unlock()
	r.borrowed--
	if r.released && r.borrowed == 0 {
		r.unchargeLocked()
	}
}

func (r *hardwareReservation) unchargeLocked() {
	g := r.gate
	claims := r.state.slots[r.key]
	delete(claims, r)
	if len(claims) == 0 {
		delete(r.state.slots, r.key)
	}
	r.state.used = r.state.usage(hardwareSlotKey{}).otherWeight
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

type hardwareRunner struct {
	Runner
	gate *hardwareCapacity
	log  *slog.Logger
	// channels is charged for software encodes that Live TV must leave room for.
	channels *channelLedger
	// cutShort, when set, notes a command that ended without an answer.
	cutShort *atomic.Bool
}

// endedWithoutAnswer tells a failure that says nothing about the hardware from
// one that FFmpeg reported: the time limit, a signal, or no start at all.
func endedWithoutAnswer(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return err != nil && ctx.Err() == context.DeadlineExceeded
	}
	if errors.Is(err, errHardwareCapacity) {
		return true
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode() < 0 || exit.ExitCode() >= 127
	}
	_, refused := errors.AsType[syscall.Errno](err)
	return refused
}

func (r hardwareRunner) Start(c Command) (Process, error) {
	return r.start(context.Background(), c)
}

func (r hardwareRunner) start(ctx context.Context, c Command) (Process, error) {
	return r.startUsing(ctx, c, r.Runner.Start)
}

func (r hardwareRunner) StartRTX(c Command) (Process, error) {
	start := r.Runner.Start
	if owner, ok := r.Runner.(RTXRunner); ok {
		start = owner.StartRTX
	}
	return r.startUsing(context.Background(), c, start)
}

func (r hardwareRunner) startUsing(ctx context.Context, c Command, start func(Command) (Process, error)) (Process, error) {
	started := time.Now()
	var res *hardwareReservation
	var release func()
	var err error
	if held := c.hardwareReservation; held != nil {
		switch {
		case ctx.Err() != nil:
			err = ctx.Err()
		case held.gate != r.gate:
			err = errHardwareCapacity
		default:
			err = held.borrow(c)
			if err == nil {
				res, release = held, held.returnBorrowed
			}
		}
	} else {
		res, err = r.gate.acquire(ctx, c, r.log)
		if res != nil {
			release = res.release
		}
	}
	if c.hardwareWait != nil {
		*c.hardwareWait = time.Since(started)
	}
	if err != nil {
		return nil, err
	}
	if r.channels != nil && !c.channelWork && softwareEncode(c) {
		// Charge before launch, so optional channel pictures start yielding
		// ahead of the first encoded picture. Never refuse or delay the encode.
		uncharge := r.channels.addOnDemand(c, softwareThreadBudget(c.hardwareLoad.width, c.hardwareLoad.height, runtime.GOMAXPROCS(0)))
		launch := start
		start = func(c Command) (Process, error) {
			p, err := launch(c)
			if p == nil {
				uncharge()
				return p, err
			}
			go func() { <-p.Done(); uncharge() }()
			return p, err
		}
	}
	p, err := start(c)
	if res == nil {
		return p, err
	}
	if p == nil {
		release()
		return nil, err
	}
	wrapped := &hardwareProcess{Process: p, reservation: res, done: make(chan struct{})}
	go func() {
		<-p.Done()
		if !wrapped.stopping.Load() && p.Err() != nil && (c.hardwareRejectedParameters == nil || !c.hardwareRejectedParameters()) {
			res.coolDown()
		}
		release()
		close(wrapped.done)
	}()
	return wrapped, err
}

func (r hardwareRunner) Run(ctx context.Context, c Command) (err error) {
	if r.cutShort != nil {
		defer func() {
			// A card that films use can refuse a test, and FFmpeg reports that
			// like an ordinary no.
			refused := err != nil && c.hardwareProbe && besideViewers(ctx) && ctx.Err() == nil
			if refused || endedWithoutAnswer(ctx, err) {
				r.cutShort.Store(true)
			}
		}()
	}
	if besideViewers(ctx) {
		c.Background = true
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(besideViewersPause):
		}
	}
	res, err := r.gate.acquire(ctx, c, r.log)
	if err != nil {
		return err
	}
	defer res.release()
	return r.runReserved(ctx, c, res)
}

func (r hardwareRunner) runReserved(ctx context.Context, c Command, res *hardwareReservation) error {
	err := r.Runner.Run(ctx, c)
	if res != nil && err != nil && (errors.Is(context.Cause(ctx), errDownloadStalled) || ctx.Err() == context.DeadlineExceeded || (!c.hardwareProbe && ctx.Err() == nil)) {
		res.coolDown()
	}
	return err
}

type hardwareProcess struct {
	Process
	reservation *hardwareReservation
	done        chan struct{}
	stopping    atomic.Bool
}

func (p *hardwareProcess) Done() <-chan struct{} { return p.done }

func (p *hardwareProcess) Stop() {
	select {
	case <-p.Process.Done():
	default:
		p.stopping.Store(true)
		p.Process.Stop()
	}
	<-p.done
}

func (p *hardwareProcess) PID() int {
	if x, ok := p.Process.(interface{ PID() int }); ok {
		return x.PID()
	}
	return 0
}

func (p *hardwareProcess) CPUTime() (time.Duration, time.Duration) {
	if x, ok := p.Process.(interface {
		CPUTime() (time.Duration, time.Duration)
	}); ok {
		return x.CPUTime()
	}
	return 0, 0
}

// Mark a watchdog stop before stopping so another session cannot immediately
// start work on the affected device.
func coolDownHardwareProcess(p Process) {
	if p, ok := p.(interface{ hardwareTimedOut() }); ok {
		p.hardwareTimedOut()
	}
}

func startHardwareCommand(ctx context.Context, r Runner, c Command) (Process, error) {
	if guarded, ok := r.(hardwareRunner); ok {
		return guarded.start(ctx, c)
	}
	return r.Start(c)
}

func (p *hardwareProcess) hardwareTimedOut() { p.reservation.coolDown() }

func (m *Manager) hasHardwareFallbackCPU() bool {
	return m.opts.cpuLoad != nil && m.opts.cpuLoad() < vaapiHighCPU
}

// The existing bounded QSV rate-control and software-decode retries handle
// unsupported parameters, before a hardware encoder has produced frames.
// skipHardwareCooldown reports whether a non-zero exit from a hardware ffmpeg
// run should skip pausing the GPU gate. Parameter/decode retries and
// non-encoder/source failures (e.g. upstream network resets) retry on hardware
// immediately without cooling down the device or dropping the node from the pool.
func skipHardwareCooldown(s runSpec, stderr string) bool {
	if (hardwareInitCheck{device: true}).failed(stderr) {
		return false
	}
	return safeHardwareParameterRetry(s, stderr) || rateControlFailure(s, stderr) || qsvEncodeFailed(s, stderr) || !looksLikeEncoderFailure(stderr, s)
}

// rateControlFailure reports an encode that the encoder's own rate control
// stopped: the device worked, but the run's rate settings could not be met.
// FFmpeg's QSV wrapper fails with "Invalid FrameType:0" when the Intel BRC
// returns an empty picture instead of overflowing the VBV buffer (#1741).
// That is a property of this run's rate plan and source, not a device fault,
// so it must not cool down the GPU or mark it unhealthy for other sessions.
func rateControlFailure(s runSpec, stderr string) bool {
	if (hardwareInitCheck{device: true}).failed(stderr) {
		return false
	}
	return s.Accel.Name == AccelQSV && strings.Contains(strings.ToLower(stderr), "invalid frametype")
}

func safeHardwareParameterRetry(s runSpec, stderr string) bool {
	lower := strings.ToLower(stderr)
	if strings.Contains(lower, "-110") || strings.Contains(lower, "timed out") {
		return false
	}
	if decodeInitFailure(stderr, s) {
		return true
	}
	return s.Accel.Name == AccelQSV && (strings.Contains(lower, "invalid video parameters") ||
		strings.Contains(lower, "unsupported rate control") || strings.Contains(lower, "ratecontrol mode is unsupported") ||
		strings.Contains(lower, "ratecontrol mode is not supported"))
}

// Render nodes are Linux paths. Accept them on any host so the device key
// does not depend on where the code runs.
func absDevicePath(p string) bool {
	return strings.HasPrefix(p, "/") || filepath.IsAbs(p)
}
