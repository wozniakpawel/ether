package transcode

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// Only a picture encoder reserves memory on a small server.
func TestSoundConversionNeedsNoEncoderMemory(t *testing.T) {
	for name, tc := range map[string]struct {
		args          []string
		video, charge bool
	}{
		"sound only":       {[]string{"-i", "x", "-c:v", "copy", "-c:a", "aac"}, false, true},
		"picture":          {[]string{"-i", "x", "-c:v", "libx264", "-c:a", "aac"}, true, true},
		"picture on a GPU": {[]string{"-i", "x", "-c:v", "h264_qsv", "-c:a", "aac"}, false, false},
		"copy":             {[]string{"-i", "x", "-c:v", "copy", "-c:a", "copy"}, false, false},
	} {
		c := Command{Args: tc.args}
		if got := softwareVideoEncode(c); got != tc.video {
			t.Errorf("%s reserves an encoder's memory: %v", name, got)
		}
		if got := softwareEncode(c); got != tc.charge {
			t.Errorf("%s is a conversion on the processor: %v", name, got)
		}
	}
}

// noteRunner notes which encoders of video were started as a measurement.
type noteRunner struct {
	Runner
	mu        sync.Mutex
	measuring []bool
}

func (r *noteRunner) note(c Command) {
	if softwareVideoEncode(c) {
		r.mu.Lock()
		r.measuring = append(r.measuring, c.measuring)
		r.mu.Unlock()
	}
}

func (r *noteRunner) Start(c Command) (Process, error) { r.note(c); return r.Runner.Start(c) }

func (r *noteRunner) Run(ctx context.Context, c Command) error {
	r.note(c)
	return r.Runner.Run(ctx, c)
}

// On a small server only one film is converted at a time. The encoders of the
// channel check must not count as one.
func TestChannelCheckEncodersAreMeasurements(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection())
	e.gen(t, "clip.mkv", 2, "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
	runner := &noteRunner{Runner: e.m.runner}
	e.m.runner = runner
	if _, err := e.m.measureChannelTier(t.Context(), filepath.Join(e.dir, "clip.mkv"), "h264", 720); err != nil {
		t.Fatal(err)
	}
	if len(runner.measuring) == 0 || slices.Contains(runner.measuring, false) {
		t.Fatalf("encoders of the check that are measurements: %v", runner.measuring)
	}
}
