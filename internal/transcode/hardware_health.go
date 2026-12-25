package transcode

import (
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const hardwareHealthCooldown = 5 * time.Minute

func (g *hardwareCapacity) coolingDown(hw core.HWAccel) bool {
	if g == nil || hw.Name == "" || hw.Name == AccelNone {
		return false
	}
	device, budget, _ := hardwareCommand(Command{
		hardwareBackend: hw.Name,
		hardwareDevice:  hw.Device,
	})
	if budget == 0 || device == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.devices[device]
	return st != nil && time.Now().Before(st.until)
}

func (m *Manager) hardwareGateLocked() *hardwareCapacity {
	if m.hwGate != nil {
		return m.hwGate
	}
	if runner, ok := m.runner.(hardwareRunner); ok {
		return runner.gate
	}
	return nil
}

// OnChange registers an additional callback invoked (outside m.mu) whenever
// owner-visible transcoder capability or hardware encoder health changes.
func (m *Manager) OnChange(fn func()) {
	if m == nil || fn == nil {
		return
	}
	m.mu.Lock()
	m.onChangeHooks = append(m.onChangeHooks, fn)
	m.mu.Unlock()
}

func (m *Manager) notifyChange() {
	if m == nil {
		return
	}
	if m.opts.onChange != nil {
		m.opts.onChange()
	}
	m.mu.Lock()
	hooks := slices.Clone(m.onChangeHooks)
	m.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

func (m *Manager) stopCooldownTimerLocked() {
	if m.hwCooldownTimer != nil {
		m.hwCooldownTimer.Stop()
		m.hwCooldownTimer = nil
	}
}

func (m *Manager) scheduleCooldownTimerLocked(now time.Time) {
	m.stopCooldownTimerLocked()
	if m.closed || m.hwLastWorking || len(m.hwFailed) == 0 {
		return
	}
	var earliest time.Time
	for _, until := range m.hwFailed {
		if !now.Before(until) {
			continue
		}
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	if earliest.IsZero() {
		return
	}
	delay := earliest.Sub(now)
	if delay <= 0 {
		return
	}
	m.hwCooldownTimer = time.AfterFunc(delay, func() {
		// Re-check WorkingHardwareEncoder so expiry updates hwLastWorking and
		// fires onChange hooks, allowing the node to rejoin the pool automatically.
		m.WorkingHardwareEncoder()
	})
}

// workingHardwareEncoder evaluates current hardware encoder usability without
// mutating tracked health state or invoking onChange callbacks.
func (m *Manager) workingHardwareEncoder() bool { return len(m.workingHardware()) > 0 }

// workingHardware lists the devices that can encode now: none that has failed
// and rests.
func (m *Manager) workingHardware() []*hardwareState {
	if m == nil {
		return nil
	}
	st := m.currentHardware()
	if st == nil || st.detectErr != "" {
		return nil
	}
	now := m.now()
	m.mu.Lock()
	if m.closed || m.cfg.VideoEncodeBlocked() || m.cfg.VideoTranscodingOff() {
		m.mu.Unlock()
		return nil
	}
	var working []*hardwareState
	for _, dev := range st.devices() {
		if dev == nil || dev.hw.Name == "" || dev.hw.Name == AccelNone || len(dev.hw.Encoders) == 0 {
			continue
		}
		if until, failed := m.hwFailed[routeFor(dev.hw)]; failed && now.Before(until) {
			continue
		}
		working = append(working, dev)
	}
	gate := m.hardwareGateLocked()
	m.mu.Unlock()
	return slices.DeleteFunc(working, func(dev *hardwareState) bool { return gate != nil && gate.coolingDown(dev.hw) })
}

// ToneMapsOnProcessor reports that the processor would decode this film or take
// the HDR out of its picture for d: no graphics card encodes now, or none of
// those that do has all of it on the card. It answers from what is known about
// the hardware; a card that was not tried yet counts as the processor.
func (m *Manager) ToneMapsOnProcessor(info core.MediaInfo, d core.Decision) bool {
	if m == nil || !m.HardwareDetected() {
		return false
	}
	return !slices.ContainsFunc(m.workingHardware(), func(st *hardwareState) bool {
		spec := runSpec{Info: info, Decision: d, Accel: st.hw, Features: st.feat}
		if !spec.usesHW() {
			return false
		}
		plan := planVideo(spec, info.Video())
		return plan.err == nil && hasHardwareDecode(plan.inputArgs) && hardwareToneGraph(plan)
	})
}

// refreshHardwareHealth updates tracked hardware health state (pruning expired
// cooldown entries and arming/disarming the cooldown expiry timer) and reports
// the current health verdict plus whether it changed since the last observation.
func (m *Manager) refreshHardwareHealth() (working bool, changed bool) {
	if m == nil {
		return false, false
	}
	now := m.now()
	next := m.workingHardwareEncoder()
	m.mu.Lock()
	for route, until := range m.hwFailed {
		if !now.Before(until) {
			delete(m.hwFailed, route)
		}
	}
	changed = !m.closed && m.hwWorkingKnown && m.hwLastWorking != next
	m.hwLastWorking = next
	m.hwWorkingKnown = true
	m.scheduleCooldownTimerLocked(now)
	m.mu.Unlock()
	return next, changed
}

// WorkingHardwareEncoder reports whether this manager currently has at least
// one detected, usable hardware video encoder that is not failed or cooling
// down. The verdict is based on detected working hardware regardless of whether
// hwAccel is set to "auto" or an explicit accelerator name. If a previously
// recorded cooldown has lapsed, tracked health is refreshed and onChange hooks
// are notified so the node can rejoin the accepting pool automatically.
func (m *Manager) WorkingHardwareEncoder() bool {
	if m == nil {
		return false
	}
	working, changed := m.refreshHardwareHealth()
	if changed {
		m.notifyChange()
	}
	return working
}

func (m *Manager) syncHardwareHealth() bool {
	_, changed := m.refreshHardwareHealth()
	return changed
}

func (m *Manager) recordHardwareFailure(hw core.HWAccel) bool {
	if m == nil || hw.Name == "" || hw.Name == AccelNone {
		return false
	}
	prev := m.workingHardwareEncoder()
	until := m.now().Add(hardwareHealthCooldown)
	m.mu.Lock()
	if m.hwFailed == nil {
		m.hwFailed = make(map[hardwareRoute]time.Time)
	}
	route := routeFor(hw)
	previous := m.hwFailed[route]
	m.hwFailed[route] = until
	if !m.closed && m.opts.hardwareCachePath != "" && previous.IsZero() && m.hwDetect != nil {
		for _, st := range m.currentHardware().devices() {
			if routeFor(st.hw) == route {
				m.invalidateHardwareFactsLocked()
				m.hwDetect.faultEpoch++
				m.hwDetect.faultRoute = route
				break
			}
		}
	}
	m.mu.Unlock()
	next, trackedChanged := m.refreshHardwareHealth()
	return (prev != next) || trackedChanged
}

// RecordHardwareFailure marks hw unhealthy for the hardware health cooldown
// window and triggers onChange callbacks if WorkingHardwareEncoder() flipped.
func (m *Manager) RecordHardwareFailure(hw core.HWAccel) {
	if m.recordHardwareFailure(hw) {
		m.notifyChange()
	}
}

func (m *Manager) recordHardwareSuccess(hw core.HWAccel) bool {
	if m == nil || hw.Name == "" || hw.Name == AccelNone {
		return false
	}
	prev := m.workingHardwareEncoder()
	m.mu.Lock()
	delete(m.hwFailed, routeFor(hw))
	m.mu.Unlock()
	next, trackedChanged := m.refreshHardwareHealth()
	return (prev != next) || trackedChanged
}

// RecordHardwareSuccess clears any recorded failure for hw and triggers
// onChange callbacks if WorkingHardwareEncoder() recovered.
func (m *Manager) RecordHardwareSuccess(hw core.HWAccel) {
	if m.recordHardwareSuccess(hw) {
		m.notifyChange()
	}
}
