package transcode

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/hoststat"
)

const (
	leastAutomaticEncodes = 2
	mostAutomaticEncodes  = 16
	automaticSpeedNeeded  = 1.25      // times real time that each of them must keep
	automaticCPUShare     = 0.75      // of the processor allowance, for all encodes together
	encodeMemory          = 400 << 20 // one 1080p conversion with its buffers
)

// encoderLimitLocked is how many videos may be converted at once: the owner's
// number, 0 for no limit, or what this server's stored check supports.
func (m *Manager) encoderLimitLocked() int {
	return m.encoderLimitStatusLocked().Effective
}

// automaticEncoderLimit counts how many 1080p encodes fit with the headroom a
// channel needs. Without a trustworthy check it is the former fixed default.
func (m *Manager) automaticEncoderLimit(cpu hoststat.CPULimit, memory int64) (limit int, measured bool) {
	c, ok := m.channelCapability(cpu.Cores)
	if !ok {
		return leastAutomaticEncodes, false
	}
	tier, _ := c.Tier("h264", 1080)
	if verdict, _ := c.Judge("h264", 1080); verdict != ChannelFast || (tier.Backend == AccelNVENC && c.Sessions == 0) {
		return leastAutomaticEncodes, false
	}
	limit = int(tier.Speed / automaticSpeedNeeded)
	cores := max(tier.Cores, leastChannelCores)
	if tier.Cores < leastChannelCores {
		cores = unmeasuredCost * (channelInputCores + ChannelWork{Codec: "h264", Height: 1080, WorkingHeight: 1080}.cores(tier.Backend != AccelNone && tier.Backend != ""))
	}
	limit = min(limit, int(cpu.Cores*automaticCPUShare/cores))
	if memory > 0 {
		limit = min(limit, int(memory/2/encodeMemory))
	}
	if c.Sessions > 0 {
		limit = min(limit, c.Sessions)
	}
	return min(max(limit, leastAutomaticEncodes), mostAutomaticEncodes), true
}

// measureEncoderSessions finds a supported number of simultaneous NVENC outputs.
// A zero means the probe did not establish a count.
func (m *Manager) measureEncoderSessions(ctx context.Context, backend string) int {
	if backend != AccelNVENC {
		return 0
	}
	st := m.hardware()
	if st.hw.Name != AccelNVENC {
		return 0
	}
	for _, sessions := range []int{mostAutomaticEncodes, 12, 8, 5, 3, leastAutomaticEncodes} {
		args := []string{"-v", "error", "-nostdin", "-f", "lavfi", "-i", "color=size=640x360:rate=30,format=yuv420p"}
		for range sessions {
			args = append(args, "-map", "0:v", "-frames:v", "15", "-c:v", "h264_nvenc")
			if gpu := nvencDevice(st.hw); gpu != "" {
				args = append(args, "-gpu", gpu)
			}
			args = append(args, "-f", "null", "-")
		}
		run, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := m.runner.Run(run, Command{Path: st.ffmpeg, Args: args, Background: true, channelWork: true, measuring: true})
		cancel()
		if err == nil {
			return sessions
		}
		if ctx.Err() != nil {
			return 0
		}
	}
	return 0
}

// EncoderLimitStatus reports the enforced limit and whether an automatic
// choice was based on a usable hardware measurement.
type EncoderLimitStatus struct {
	Effective int
	Automatic bool
	Measured  bool
}

func (m *Manager) EncoderLimitStatus() EncoderLimitStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.encoderLimitStatusLocked()
}

func (m *Manager) encoderLimitStatusLocked() EncoderLimitStatus {
	if n := m.cfg.MaxTranscodes; n != config.AutomaticTranscodes {
		return EncoderLimitStatus{Effective: max(0, n)}
	}
	n, measured := m.automaticEncoderLimit(hoststat.CPUAllowance(), hoststat.OptionalMemoryLimit())
	return EncoderLimitStatus{Effective: n, Automatic: true, Measured: measured}
}
