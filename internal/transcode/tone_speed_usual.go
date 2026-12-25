package transcode

import (
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/hoststat"
)

// usualSpeeds has the speed measured that nearly every HDR film asks for, in a quiet
// moment and without a Play: from 4K to an ordinary 8-bit picture. Without it the
// first such film plays at 720p, however fast the server is. Guarded by the cache's mu.
type usualSpeeds struct {
	keys    []vaapiSpeedKey // to 720p; the larger pictures follow
	running bool
	reread  bool   // the stored speeds were read once more
	waited  int    // passes spent waiting for the processor
	waits   string // the reason in the log
	rests   map[vaapiSpeedKey]usualRest
}

// usualRest puts off a speed that could not be measured, longer each time.
type usualRest struct {
	until time.Time
	times int
}

const (
	// usualWaitsMost is how many passes, one a second, the measurement waits while
	// other programs hold the processor. Then it runs beside them.
	usualWaitsMost = 600
	// usualMemory is what Ether must be allowed to use: half of an ordinary PC with
	// 8 GB, which reports a little less. Making the 4K sample takes FFmpeg 1.8 GB,
	// playing it 0.9 GB. With less, only a Play has it measured.
	usualMemory = 7 << 29
)

func (c *vaapiSpeedCache) wantUsual() {
	st := c.state()
	if c.m.opts.hardwareCachePath == "" || st.hw.NoGPUTonemap || vaapiCPUToneFilter(st.feat, false) == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.usual.rests = make(map[vaapiSpeedKey]usualRest)
	c.usual.keys = nil
	for _, codec := range []string{"h264", "hevc"} {
		if encoder := codec + "_" + st.hw.Name; st.feat.hasEncoder(encoder) {
			c.usual.keys = append(c.usual.keys, vaapiSpeedKey{vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: encoder}, input: 2160, output: 720})
		}
	}
}

// nextUsual is the next of these speeds to measure, if one is missing.
func (c *vaapiSpeedCache) nextUsual() (vaapiSpeedKey, bool) {
	c.mu.Lock()
	keys, running := c.usual.keys, c.usual.running
	c.mu.Unlock()
	if running {
		return vaapiSpeedKey{}, false
	}
	for _, key := range keys {
		for larger := true; larger; {
			result, ok := c.measured(key)
			if !ok {
				c.mu.Lock()
				entry, rest := c.runs[key], c.usual.rests[key]
				c.mu.Unlock()
				if entry != nil && !entry.finished() || c.m.now().Before(rest.until) {
					break // a Play has asked for it, or it rests
				}
				return key, true
			}
			key, larger = higherToneSpeedKey(key, result)
		}
	}
	return vaapiSpeedKey{}, false
}

func (e *vaapiSpeedEntry) finished() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

// usualWaitsFor says why a measurement that nobody waits for may not begin now.
func (c *vaapiSpeedCache) usualWaitsFor() string {
	switch m := c.m; {
	case !m.channelCheckAllowed():
		return "the database is being updated"
	case m.opts.firstSync != nil && m.opts.firstSync():
		return "the first catalogue sync runs"
	case hoststat.OptionalMemoryLimit() < usualMemory:
		return "Ether may not use enough memory"
	}
	if cache, ok := c.state().feat.decode.(*decodeProbeCache); ok {
		// They find out how the card converts HDR. Before that only the processor's
		// speed could be measured, and it would not count afterwards.
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if cache.running || len(cache.pending) != 0 || len(cache.observed) != 0 {
			return "the graphics card is being checked"
		}
	}
	return ""
}

func (c *vaapiSpeedCache) usualWaits(reason string) {
	c.mu.Lock()
	changed := reason != c.usual.waits
	c.usual.waits = reason
	c.mu.Unlock()
	if changed {
		c.m.log.Info("measuring the HDR speed waits", "accel", c.state().hw.Name, "reason", reason)
	}
}

// checkUsual starts the next of these measurements, one at a time.
func (c *vaapiSpeedCache) checkUsual() {
	if _, ok := c.nextUsual(); !ok {
		return
	}
	if reason := c.usualWaitsFor(); reason != "" {
		c.usualWaits(reason)
		return
	}
	if c.m.busyForCheck() {
		c.mu.Lock()
		c.usual.waited++
		waits := c.usual.waited < usualWaitsMost
		c.mu.Unlock()
		if waits {
			c.usualWaits("other work keeps the processor busy")
			return
		}
	}
	c.mu.Lock()
	reread := c.usual.reread
	c.usual.reread = true
	c.mu.Unlock()
	if cache, ok := c.state().feat.decode.(*decodeProbeCache); ok && !reread {
		// After an update the rows of the version before get their new keys only
		// when the server runs, later than the first read.
		c.loadStored(c.ctx, cache)
	}
	key, ok := c.nextUsual()
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok && c.ctx.Err() == nil {
		c.usual.running = true
		c.wg.Go(func() {
			c.measureUsual(key)
			c.mu.Lock()
			c.usual.running = false
			c.mu.Unlock()
		})
	}
}

func (c *vaapiSpeedCache) measureUsual(key vaapiSpeedKey) {
	m := c.m
	log := m.log.With("accel", c.state().hw.Name, "encoder", key.encoder, "output", key.output)
	method := c.toneMethod(key)
	revision := c.state().toneCapabilityRevision()
	quiet, finish := m.waitForHardwareAnalysis(c.ctx)
	if finish == nil {
		return
	}
	turn, endTurn := m.channelCheck.plays.turn(quiet)
	if turn == nil {
		finish()
		c.usualWaits("a film starts")
		return
	}
	// The wait may have been long.
	busy, reason := m.busyForCheck(), c.usualWaitsFor()
	if reason != "" || !m.currentHardwareContains(c.state()) {
		endTurn()
		finish()
		if reason != "" {
			c.usualWaits(reason)
		}
		return
	}
	log.Info("measuring the HDR speed", "busy", busy)
	c.mu.Lock()
	c.usual.waits = ""
	c.mu.Unlock()
	result, err := c.benchmark(turn, key, method, revision)
	undisturbed := endTurn()
	undisturbed = finish() && undisturbed
	if !undisturbed {
		log.Info("measuring the HDR speed ended; a film starts")
		return
	}
	// Other work can only lower the speed: a pass counts, a poor result does not.
	busy = busy || c.usualWaitsFor() != ""
	if err == nil && busy && !result.realTime(false) {
		err = fmt.Errorf("%.2fx on the processor and %.2fx on the card beside other work", result.cpu, result.gpu)
	}
	if err == nil {
		c.mu.Lock()
		if entry := c.runs[key]; entry == nil || entry.finished() {
			done := make(chan struct{})
			close(done)
			c.runs[key] = &vaapiSpeedEntry{done: done, result: result}
		}
		c.mu.Unlock()
		m.hardwareSpeedRevision.Add(1)
		if result.method != "" || result.cpuScale {
			c.saveMeasurement(key, result)
		}
		if _, ok := c.measured(key); ok {
			log.Info("HDR speed measured", "cpu", fmt.Sprintf("%.2fx", result.cpu), "gpu", fmt.Sprintf("%.2fx", result.gpu), "gpuMethod", result.method)
			return
		}
		err = errors.New("the graphics card was checked again meanwhile")
	}
	c.mu.Lock()
	rest := c.usual.rests[key]
	pause := min(channelRecheckAfter<<min(rest.times, 6), channelRecheckMost)
	c.usual.rests[key] = usualRest{until: m.now().Add(pause), times: rest.times + 1}
	c.mu.Unlock()
	log.Info("the HDR speed will be measured again", "in", pause, "err", err)
}
