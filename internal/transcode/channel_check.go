package transcode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
)

// ChannelSpeedNeeded is how much faster than real time a picture must be made
// before a channel uses it.
const ChannelSpeedNeeded = 1.4

// channelCheckVersion changes when the measured pipeline does, so a stored
// result is measured again after an update.
const channelCheckVersion = 1

// uhdCheckVersion is the same for the 4K part alone. Another one repeats the
// check while the smaller pictures' results stay in use.
const uhdCheckVersion = 1

// channelCheckFormat changes when the stored result's layout does.
const channelCheckFormat = 1

// ChannelTier is one measured channel picture at 30 fps.
type ChannelTier struct {
	Codec   string  `json:"codec"`
	Height  int     `json:"height"`
	Backend string  `json:"backend"` // what really encoded it
	Speed   float64 `json:"speed"`   // times real time
	Cores   float64 `json:"cores"`   // processor cores used per second of picture
}

// ChannelCapability is this server's stored channel check.
type ChannelCapability struct {
	Tiers []ChannelTier `json:"tiers"`
	Cores float64       `json:"cores"` // processor allowance it was measured with
	// Sessions is the measured NVENC session limit when one was checked.
	Sessions int `json:"sessions,omitempty"`
	// Checked is the full identity of the check, which includes the Ether
	// release. Another one asks for a new check; the result stays usable.
	Checked string `json:"checked"`
	// UHD is the version of the 4K part, 0 while that has no final answer.
	UHD int `json:"uhd,omitempty"`
	// uhdDoubt is why 4K did not pass, if a quieter server might give another answer.
	uhdDoubt string
}

// UHDChecked reports a final answer about 4K.
func (c ChannelCapability) UHDChecked() bool { return c.UHD != 0 }

// Tier returns the result for one picture height.
func (c ChannelCapability) Tier(codec string, height int) (ChannelTier, bool) {
	for _, t := range c.Tiers {
		if t.Codec == codec && t.Height == height {
			return t, true
		}
	}
	return ChannelTier{}, false
}

// ChannelVerdict is what the stored check says about one picture height.
type ChannelVerdict uint8

const (
	// ChannelInDoubt means there is no usable result: none yet, one that this
	// server's processors make implausible, or a graphics card slower than real
	// time. It says nothing against the picture.
	ChannelInDoubt ChannelVerdict = iota
	ChannelFast
	ChannelSlow
)

// plausibleCoreSpeed is the least a working core contributes at 1080p, counting
// at most four. Old low-power cores measure above it; a far lower result means
// the check was disturbed or wrong.
const plausibleCoreSpeed = 0.2

// Judge reads the result for one height. speed is 0 when in doubt.
func (c ChannelCapability) Judge(codec string, height int) (verdict ChannelVerdict, speed float64) {
	t, ok := c.Tier(codec, height)
	if !ok {
		return ChannelInDoubt, 0
	}
	least := 1.0
	if t.Backend == "" || t.Backend == AccelNone {
		least = plausibleCoreSpeed * min(max(c.Cores, 1), 4) * (1080 * 1080) / float64(height*height)
	}
	switch {
	case t.Speed >= ChannelSpeedNeeded:
		return ChannelFast, t.Speed
	case t.Speed < least:
		return ChannelInDoubt, 0
	}
	return ChannelSlow, t.Speed
}

type channelCheck struct {
	result atomic.Pointer[verifiedCapability]
	start  sync.Once
	runs   atomic.Int64 // attempted checks
	// identity replaces the verified hardware identity in tests.
	identity func() channelIdentity
	measure  func(context.Context) (ChannelCapability, error) // replaces the pipeline in tests
	path     string                                           // of the stored result, set before the check starts
	plays    startingPlays
}

// startingPlays keeps the check away from every film that is about to start,
// also one that is not converted: opening it needs the processor, too.
type startingPlays struct {
	mu     sync.Mutex
	opens  int                // plays being opened
	opened time.Time          // when the last of them was
	cancel context.CancelFunc // ends the turn of a check
}

// pictureAfter is how long after its film was opened a player shows a picture.
const pictureAfter = 15 * time.Second

// PlayStarts says that somebody pressed Play. A running check of the channel
// speed ends at once, and none begins until the picture runs. Call opened when
// the film is open or could not be opened.
func (m *Manager) PlayStarts() (opened func()) {
	p := &m.channelCheck.plays
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opens++
	if p.cancel != nil {
		p.cancel()
	}
	return sync.OnceFunc(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.opens--
		p.opened = time.Now()
	})
}

// turn gives a check its context, or none while a film starts.
func (p *startingPlays) turn(ctx context.Context) (run context.Context, finish func() (undisturbed bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.opens > 0 || !p.opened.IsZero() && time.Since(p.opened) < pictureAfter {
		return nil, nil
	}
	run, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	return run, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.cancel = nil
		undisturbed := run.Err() == nil
		cancel()
		return undisturbed
	}
}

// channelCheckRun is the mark of a check on disk while it runs.
type channelCheckRun struct {
	Check string
	Times int // started in a row without an end
	At    time.Time
}

// markChannelCheck names the check on disk before it starts any process, and
// takes the name away when the check returns or ctx ends it. Only a server that
// was killed or crashed leaves it behind: it must not start the same check at
// every start and be killed again.
func (m *Manager) markChannelCheck(ctx context.Context) (finished func(), err error) {
	path, check := m.channelCheck.path, m.channelIdentity().check
	if path == "" {
		return func() {}, nil
	}
	run := channelCheckRun{Check: check, Times: 1, At: time.Now()}
	if last, ok := readChannelCheckRun(path, check); ok {
		run.Times += last.Times
	}
	path += channelCheckMark
	if err := WriteCapabilityCache(path, channelCheckFormat, check, run); err != nil {
		return nil, fmt.Errorf("mark the check as running: %w", err)
	}
	remove := sync.OnceFunc(func() {
		if err := os.Remove(path); err != nil {
			m.log.Warn("finished channel check stays marked as running", "err", err)
		}
	})
	// An orderly stop may not wait for the check to return.
	stop := context.AfterFunc(ctx, remove)
	return func() { stop(); remove() }, nil
}

const channelCheckMark = ".running"

// readChannelCheckRun returns the mark that a check left behind, for this Ether
// release and hardware.
func readChannelCheckRun(path, check string) (channelCheckRun, bool) {
	key, run, err := ReadCapabilityCache[channelCheckRun](path+channelCheckMark, channelCheckFormat)
	return run, err == nil && check != "" && key == check && run.Check == check
}

// channelCheckHeld is how long to wait before a check is tried again that the
// server did not survive. An update or a power cut may have ended it, so the
// first try comes soon. A check that ends the server each time comes rarely.
func channelCheckHeld(path string, id channelIdentity) time.Duration {
	run, ok := readChannelCheckRun(path, id.check)
	if !ok {
		return 0
	}
	gap := []time.Duration{10 * time.Minute, 24 * time.Hour, 7 * 24 * time.Hour}[min(max(run.Times, 1), 3)-1]
	return min(max(0, gap-time.Since(run.At)), gap)
}

func (m *Manager) measureOnce(ctx context.Context) (ChannelCapability, error) {
	finished, err := m.markChannelCheck(ctx)
	if err != nil {
		return ChannelCapability{}, err
	}
	defer finished()
	if m.channelCheck.measure != nil {
		return m.channelCheck.measure(ctx)
	}
	return m.measureChannelsOnce(ctx)
}

// channelIdentity says what a check is valid for. All of it is read from
// memory. Both keys are empty while the hardware is being verified, after it
// failed, and when it changed.
type channelIdentity struct {
	hardware string // verified hardware, driver, FFmpeg build and settings
	check    string // the same with the Ether release, probe version and the card found
	epoch    uint64 // counts the owner's Re-tests
}

type verifiedCapability struct {
	hardware string
	ChannelCapability
}

func (m *Manager) channelIdentity() channelIdentity {
	if m.channelCheck.identity != nil {
		return m.channelCheck.identity()
	}
	id := channelIdentity{hardware: m.HardwareCompatibilityKey(), check: m.HardwareCapabilityKey(), epoch: m.HardwareRetestEpoch()}
	if id.check != "" {
		// A card that failed one detection has the same keys when it is found.
		id.check += "/" + m.currentHardware().hw.Name
	}
	return id
}

// ChannelCapability returns the stored check for the hardware in use now. It
// only reads memory: nothing that plays or opens a channel can start, queue or
// wait for a check. ok is false when there is no result for this verified
// hardware, or the server now has less processor time than the check had.
func (m *Manager) ChannelCapability() (ChannelCapability, bool) {
	return m.channelCapability(hoststat.CPUAllowance().Cores)
}

func (m *Manager) channelCapability(cores float64) (ChannelCapability, bool) {
	r := m.channelCheck.result.Load()
	if r == nil || r.hardware == "" || r.hardware != m.channelIdentity().hardware || cores < r.Cores*0.95 {
		return ChannelCapability{}, false
	}
	return r.ChannelCapability, true
}

// StartChannelCheck measures how fast this server runs the real channel
// pipeline, once per verified hardware, driver, FFmpeg build and Ether release,
// and keeps the answer in path. The server calls it at startup. It works in the
// background, only while no one is playing, and gives way at once.
func (m *Manager) StartChannelCheck(ctx context.Context, path string) {
	m.channelCheck.start.Do(func() {
		m.wg.Go(func() { m.channelCheckLoop(ctx, path) })
	})
}

const (
	channelIdentityPoll = 2 * time.Second
	// channelRecheckAfter spaces repeated checks without a full answer, more
	// each time up to channelRecheckMost.
	channelRecheckAfter = 10 * time.Minute
	channelRecheckMost  = 6 * time.Hour
)

func (m *Manager) channelCheckLoop(ctx context.Context, path string) {
	m.channelCheck.path = path
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-m.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	poll := time.NewTicker(channelIdentityPoll)
	defer poll.Stop()
	epoch, retest, repeats := m.channelIdentity().epoch, false, 0
	var again time.Time
	var settled channelIdentity
	for {
		id := m.channelIdentity()
		if id.epoch != epoch {
			epoch, retest, repeats = id.epoch, true, 0
		}
		if !again.IsZero() && time.Now().After(again) {
			again, retest = time.Time{}, true
		}
		if id.hardware != "" && (id != settled || retest) {
			settled = id
			if m.settleChannelCheck(ctx, path, id, retest) {
				retest = false
				if held := channelCheckHeld(path, id); held > 0 {
					again = time.Now().Add(held)
				} else if c, _ := m.ChannelCapability(); m.channelVerdict() == ChannelInDoubt || !c.UHDChecked() {
					// Something disturbed the check. Try later rather than keep an
					// answer that cannot be right, or none about 4K.
					again = time.Now().Add(min(channelRecheckAfter<<min(repeats, 6), channelRecheckMost))
					repeats++
				}
			} else {
				settled = channelIdentity{} // changed or busy; look again
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		}
	}
}

// settleChannelCheck uses the stored result for id, and measures when there is
// none or another release made it. It reports whether id now has its result.
func (m *Manager) settleChannelCheck(ctx context.Context, path string, id channelIdentity, retest bool) bool {
	key := fmt.Sprintf("%s/channel-%d", id.hardware, channelCheckVersion)
	storedKey, stored, err := ReadCapabilityCache[ChannelCapability](path, channelCheckFormat)
	usable := err == nil && !retest && storedKey == key && len(stored.Tiers) > 0 && stored.Cores <= hoststat.CPUAllowance().Cores*1.05
	if usable && m.channelIdentity().hardware == id.hardware {
		m.channelCheck.result.Store(&verifiedCapability{id.hardware, stored})
		tier, _ := stored.Tier("h264", 1080)
		if stored.Checked == id.check && !outgrown(stored) && stored.UHD == uhdCheckVersion && (tier.Backend != AccelNVENC || stored.Sessions > 0) {
			return true
		}
	}
	if id.check == "" {
		return false // the hardware itself is still being checked
	}
	if held := channelCheckHeld(path, id); held > 0 && !retest {
		m.log.Warn("the last channel check did not finish because Ether went down; channels keep the picture they had, and Re-test runs the check at once", "again_in", held.Round(time.Second))
		return true
	}
	keep := func(result ChannelCapability, uhd int) {
		result.Checked, result.UHD = id.check, uhd
		m.channelCheck.result.Store(&verifiedCapability{id.hardware, result})
		if err := WriteCapabilityCache(path, channelCheckFormat, key, result); err != nil {
			m.log.Warn("channel check could not be stored", "err", err)
		}
	}
	result, err := m.measureChannels(ctx, func() bool { return m.channelIdentity() == id }, func(c ChannelCapability) {
		// An earlier full answer for this hardware is worth more than half a new one.
		old := m.channelCheck.result.Load()
		if old != nil && old.hardware == id.hardware && old.UHDChecked() {
			if !outgrown(old.ChannelCapability) {
				return
			}
			if uhd, ok := old.Tier("hevc", 2160); ok {
				c.Tiers = append(c.Tiers, uhd) // it holds with more cores, too
			}
		}
		keep(c, 0)
	})
	if ctx.Err() != nil || errors.Is(err, errChannelHardwareChanged) {
		return false
	}
	if errors.Is(err, errUHDUndecided) {
		m.log.Info("4K channels stay unchecked for now; the server was busy each time, and the check is repeated later", "err", err)
		return true
	}
	if err != nil {
		m.log.Info("channel check could not finish and is repeated later; channels keep their ordinary picture", "err", err)
		return true
	}
	keep(result, uhdCheckVersion)
	for _, t := range result.Tiers {
		m.log.Info("channel check", "height", t.Height, "codec", t.Codec, "backend", t.Backend, "speed", fmt.Sprintf("%.2fx", t.Speed), "cores", fmt.Sprintf("%.2f", t.Cores), "allowance", result.Cores)
	}
	return true
}

// outgrown reports a result from when the server had fewer cores, at most four
// fifths of today's. It stays in use, since more cores only help, until a new
// check has replaced it.
func outgrown(c ChannelCapability) bool { return c.Cores <= hoststat.CPUAllowance().Cores*0.8 }

var errChannelHardwareChanged = errors.New("the graphics hardware or its settings changed")

// errUHDUndecided ends a check whose smaller pictures were kept.
var errUHDUndecided = errors.New("no fair 4K measurement")

const (
	uhdTries = 6 // on a busy server, before 4K waits for a later check
	// channelCheckWait looks again soon, so a finished upgrade or play is noticed.
	channelCheckWait = 30 * time.Second
)

func (m *Manager) channelVerdict() ChannelVerdict {
	c, _ := m.ChannelCapability()
	verdict, _ := c.Judge("h264", 1080)
	return verdict
}

// channelCheckBlocker names what keeps the check from running now.
func (m *Manager) channelCheckBlocker() string {
	m.channels.mu.Lock()
	idle := len(m.channels.decoders) == 0 && len(m.channels.onDemand) == 0 && len(m.channels.grants) == 0
	m.channels.mu.Unlock()
	switch {
	case !idle:
		return "video is being converted"
	case !m.hardwareChecksIdle():
		return "someone is playing"
	case !m.channelCheckAllowed():
		return "the database is being upgraded"
	}
	return ""
}

// channelCheckAllowed reports that nothing but viewers could be in the way.
func (m *Manager) channelCheckAllowed() bool {
	return m.opts.channelCheckReady == nil || m.opts.channelCheckReady()
}

// busyForCheck reports that other programs hold much of the processor. That can
// only lower a measured speed: a pass still counts, a poor result does not.
func (m *Manager) busyForCheck() bool {
	return m.opts.cpuLoad != nil && m.opts.cpuLoad() >= 50
}

// measureChannels returns a result that counts. If only 4K was disturbed, it hands
// the smaller pictures to partial, for use now, and measures again. After a
// minute without a quiet moment it measures beside the viewers, carefully. A pass
// counts then, too. A poor result does not, and the next try comes later.
func (m *Manager) measureChannels(ctx context.Context, unchanged func() bool, partial func(ChannelCapability)) (ChannelCapability, error) {
	beside, besideTries := time.Now().Add(quietPatience), 0
	for attempt, undecided := 0, 0; ; {
		if !unchanged() {
			return ChannelCapability{}, errChannelHardwareChanged
		}
		run, finish := vaapiCalibration.waitIdleFor(yieldToStarts(waitQuietUntil(ctx, beside)), false)
		if run == nil {
			return ChannelCapability{}, ctx.Err()
		}
		var result ChannelCapability
		err := errors.New("the server is busy")
		blocked := m.channelCheckBlocker()
		turn, endTurn := m.channelCheck.plays.turn(run)
		if turn == nil {
			// It asks again soon; only a check that ran moves the next one on.
			blocked, endTurn = "a film starts", func() bool { return true }
		} else if blocked != "" && besideViewers(run) && m.channelCheckAllowed() {
			blocked = ""
			beside = time.Now().Add(min(channelRecheckAfter<<min(besideTries, 6), channelRecheckMost))
			besideTries++
			m.log.Info("checking the channel speed beside viewers; the server did not become quiet")
		}
		if blocked != "" {
			m.log.Debug("channel check waits", "reason", blocked, "attempt", attempt+1)
		} else {
			attempt++
			m.channelCheck.runs.Add(1)
			busy := m.busyForCheck()
			result, err = m.measureOnce(turn)
			// The check itself loads the server, so only what began beside it counts.
			busy = busy || m.channelCheckBlocker() != ""
			if err == nil && busy {
				if verdict, speed := result.Judge("h264", 1080); verdict != ChannelFast {
					err = fmt.Errorf("%.1fx at 1080p while other programs kept the processor busy", speed)
				} else if result.uhdDoubt != "" {
					undecided++
					err = fmt.Errorf("%w: %s while the server was busy", errUHDUndecided, result.uhdDoubt)
				}
				if err != nil {
					m.log.Info("channel check will be repeated", "reason", err)
				}
			}
		}
		undisturbed := endTurn()
		undisturbed = finish() && undisturbed
		if !undisturbed && besideViewers(run) {
			beside, besideTries = time.Now().Add(quietPatience), max(0, besideTries-1) // a film started
		}
		if !unchanged() {
			return ChannelCapability{}, errChannelHardwareChanged
		}
		if err == nil && undisturbed {
			return result, nil
		}
		if undisturbed && errors.Is(err, errUHDUndecided) {
			if undecided == 1 {
				partial(result)
			}
			if undecided >= uhdTries {
				return ChannelCapability{}, err
			}
		} else if undisturbed && blocked == "" && attempt >= 4 && m.channelCheckBlocker() == "" && !m.busyForCheck() {
			return ChannelCapability{}, err
		}
		wait := channelCheckWait
		if blocked == "" {
			wait = min(channelCheckWait<<min(max(attempt-1, 0), 5), 10*time.Minute)
		}
		select {
		case <-ctx.Done():
			return ChannelCapability{}, ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (m *Manager) measureChannelsOnce(ctx context.Context) (ChannelCapability, error) {
	dir, err := os.MkdirTemp(m.tempDir, "channel-check-")
	if err != nil {
		return ChannelCapability{}, err
	}
	defer os.RemoveAll(dir)
	// Like an ordinary film: 24 fps, moving detail, light grain, about 10 Mbps.
	clip := filepath.Join(dir, "clip.mkv")
	generate := Command{Path: m.hardware().ffmpeg, Background: true, channelWork: true, measuring: true, Args: []string{"-v", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=24000/1001,scroll=h=0.002:v=0.001,noise=alls=3:allf=t+u",
		"-f", "lavfi", "-i", "sine=f=440:r=48000", "-t", "3", "-c:v", "libx264", "-preset", "veryfast", "-b:v", "10M", "-maxrate", "15M", "-bufsize", "20M", "-g", "48",
		"-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2", clip}}
	clipCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := m.runner.Run(clipCtx, generate); err != nil {
		return ChannelCapability{}, fmt.Errorf("test clip: %w", err)
	}
	result := ChannelCapability{Cores: hoststat.CPUAllowance().Cores}
	for _, height := range []int{720, 1080} {
		var tier ChannelTier
		for range 3 { // the best run is the least disturbed one
			run, err := m.measureChannelTier(ctx, clip, "h264", height)
			if err != nil {
				return ChannelCapability{}, fmt.Errorf("%dp: %w", height, err)
			}
			if run.Speed > tier.Speed {
				tier = run
			}
		}
		result.Tiers = append(result.Tiers, tier)
	}
	result.Sessions = m.measureEncoderSessions(ctx, result.Tiers[len(result.Tiers)-1].Backend)
	tier, err := m.measureUHD(ctx, dir, result)
	switch {
	case err == nil:
		result.Tiers = append(result.Tiers, tier)
		if verdict, _ := result.Judge("hevc", 2160); verdict != ChannelFast {
			result.uhdDoubt = fmt.Sprintf("%.1fx at 4K", tier.Speed)
		}
	case ctx.Err() == nil:
		m.log.Info("this server keeps its channels at 1080p", "reason", err)
		if !errors.Is(err, errNoUHD) {
			result.uhdDoubt = err.Error()
		}
	}
	return result, nil
}

const (
	// uhdNeeds1080 is the 1080p speed below which 4K, with four times the
	// pixels, is not worth trying.
	uhdNeeds1080 = 3
	// uhdMemory leaves room for the raw 4K pictures between the processes: a
	// channel's raw pictures were measured at up to 3 GB. Ether may use about
	// half of what a machine reports, 7 to 8 GiB with 16 GB. A container of
	// 8 GiB gives it 6 GiB and FFmpeg only 2, so the limit is above that.
	uhdMemory = 7 << 30
)

// UHDChannelMemory reports room for a 4K channel's raw pictures under the memory
// limit in force now, which may be lower than when the check ran.
func (m *Manager) UHDChannelMemory() bool { return hoststat.OptionalMemoryLimit() >= uhdMemory }

// errNoUHD marks a limit that a quieter server would not change.
var errNoUHD = errors.New("4K is not tried")

// measureUHD times a 4K channel from a 4K HDR film: decoding, conversion to
// SDR, both raw copies and HEVC. Its failure says nothing about smaller pictures.
func (m *Manager) measureUHD(ctx context.Context, dir string, measured ChannelCapability) (ChannelTier, error) {
	full, _ := measured.Tier("h264", 1080)
	switch {
	case full.Speed < uhdNeeds1080:
		return ChannelTier{}, fmt.Errorf("1080p runs at %.1fx", full.Speed)
	case !m.UHDChannelMemory():
		return ChannelTier{}, fmt.Errorf("%w: not enough memory for raw 4K pictures", errNoUHD)
	}
	clip := filepath.Join(dir, "uhd.mkv")
	run, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := m.runner.Run(run, Command{Path: m.hardware().ffmpeg, Background: true, channelWork: true, measuring: true, Args: []string{"-v", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24000/1001,scroll=h=0.002:v=0.001,noise=alls=3:allf=t+u",
		"-f", "lavfi", "-i", "sine=f=440:r=48000", "-t", "3", "-c:v", "libx265", "-preset", "ultrafast", "-b:v", "30M", "-g", "48", "-pix_fmt", "yuv420p10le",
		"-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc",
		"-x265-params", "log-level=error:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc", "-c:a", "aac", "-ac", "2", clip}}); err != nil {
		return ChannelTier{}, fmt.Errorf("4K test clip: %w", err)
	}
	var best ChannelTier
	for range 3 {
		tier, err := m.measureChannelTier(ctx, clip, "hevc", 2160)
		if err != nil {
			return ChannelTier{}, err
		}
		if tier.Speed > best.Speed {
			best = tier
		}
	}
	return best, nil
}

// measuringKey marks the work of measuring this server (Command.measuring).
type measuringKey struct{}

// measureChannelTier runs one channel as fast as it goes for about a second.
func (m *Manager) measureChannelTier(ctx context.Context, clip, codec string, height int) (ChannelTier, error) {
	if besideViewers(ctx) {
		select { // leave the viewers' films time to catch up
		case <-ctx.Done():
			return ChannelTier{}, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, measuringKey{}, true), 30*time.Second)
	defer cancel()
	pixels := "yuv420p"
	if _, hardware := videoEncoder(codec, m.HWAccel(), features{}); hardware {
		pixels = "nv12"
	}
	f := RawFormat{Width: height * 16 / 9, Height: height, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: pixels}
	id := "channel-check-" + strconv.Itoa(height)
	request := DecoderRequest{SessionID: id, InputURL: clip, Format: f, Loop: true}
	if height > 1080 {
		request.Convert = true
		info, err := m.Probe(ctx, clip) // as for a programme
		if err != nil {
			return ChannelTier{}, err
		}
		request.InputVideo = info.Video()
	}
	dec, err := m.StartDecoder(ctx, request)
	if err != nil {
		return ChannelTier{}, err
	}
	defer dec.Close()
	// The check runs under the idle-analysis reservation, not a viewer slot.
	grant := &ChannelGrant{m: m, yield: make(chan struct{}), slot: &transcodeSlot{}}
	enc, err := m.StartEncoder(ctx, EncoderRequest{SessionID: id, Source: f, Grant: grant, SegmentDuration: 2 * time.Second,
		Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: codec, AudioCodec: "aac", MaxHeight: height,
			BitrateKbps: map[int]int{720: 5000, 1080: 8000, 2160: 20000}[height], AudioChannels: 2, AudioSampleRate: 48000}})
	if err != nil {
		return ChannelTier{}, err
	}
	defer enc.Close()
	// Fill every queue first, so accepted pictures are encoded pictures.
	const warm, least, most = 60, 30, 600
	var from time.Time
	frames := 0
	for ; frames < warm+most; frames++ {
		if frames == warm {
			from = time.Now()
		}
		if frames >= warm+least && time.Since(from) >= time.Second {
			break
		}
		frame, err := dec.Next(ctx)
		if err != nil {
			return ChannelTier{}, err
		}
		if err := enc.Write(ctx, frame); err != nil {
			return ChannelTier{}, err
		}
	}
	speed := float64(frames-warm) / 30 / time.Since(from).Seconds()
	if d, ok := dec.(*continuousDecoder); ok && height > 1080 {
		m.log.Debug("channel check decoder", "height", height, "route", d.libraryRoute)
	}
	backend := AccelNone
	if source, ok := enc.(interface{ VideoBackend() string }); ok && source.VideoBackend() != "" {
		backend = source.VideoBackend()
	}
	encoder := enc.(*continuousEncoder).currentChild()
	processes := []*continuousProcess{dec.(*continuousDecoder).continuousProcess}
	if encoder != nil {
		processes = append(processes, encoder.proc)
	}
	enc.Close()
	dec.Close()
	used := time.Duration(0)
	for _, p := range processes {
		if p == nil {
			continue
		}
		<-p.done
		if source, ok := p.proc.(interface {
			CPUTime() (time.Duration, time.Duration)
		}); ok {
			user, system := source.CPUTime()
			used += user + system
		}
	}
	return ChannelTier{Codec: codec, Height: height, Backend: backend, Speed: speed, Cores: used.Seconds() / (float64(frames) / 30)}, nil
}

// leastChannelCores is the least a 1080p channel can plausibly use.
const leastChannelCores = 0.08

// channelCost scales the ledger's model to this server: what one 1080p (or
// 720p) channel really used against what the model expected. It follows the
// stored check, so it returns to the model when the hardware changes.
func (m *Manager) channelCost() float64 {
	c, ok := m.ChannelCapability()
	if !ok {
		return unmeasuredCost
	}
	return c.cost()
}

func (c ChannelCapability) cost() float64 {
	for _, height := range []int{1080, 720} {
		t, ok := c.Tier("h264", height)
		if verdict, _ := c.Judge("h264", height); !ok || verdict == ChannelInDoubt {
			continue
		}
		// A channel that decodes and copies raw pictures cannot be nearly free:
		// some systems lose part of a child process's time.
		if t.Cores < leastChannelCores*channelScale(t.Height, 30, 1) {
			return unmeasuredCost
		}
		work := ChannelWork{Codec: t.Codec, Height: t.Height, WorkingHeight: t.Height}
		model := channelInputCores*channelScale(t.Height, 30, 1) + work.cores(t.Backend != AccelNone && t.Backend != "")
		return min(1, t.Cores/model) // the model is already pessimistic
	}
	return unmeasuredCost
}
