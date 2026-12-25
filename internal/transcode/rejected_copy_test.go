package transcode

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// What ffmpeg 8.1 prints for every packet of the release in #1941. It ends
// the error without a line break, so the next message joins it.
const rejectedPacket = "[dovi_rpu @ 0x5555c7acb300] Failed to read unit 8 (type 39): Invalid data found when processing input.\n" +
	"[dovi_rpu @ 0x5555c7acb300] Failed to read access unit from packet.\n" +
	"[vost#0:0/copy @ 0x5555c7acaec0] Error applying bitstream filters to a packet: Invalid data found when processing inputBuffering period SEI requires HRD parameters to be present in SPS.\n"

// rejectingRunner prints stderr for the first run and leaves it running.
type rejectingRunner struct {
	*fakeRunner
	stderr string
}

func (f *rejectingRunner) Start(cmd Command) (Process, error) {
	p, err := f.fakeRunner.Start(cmd)
	if err == nil && f.startCount() == 1 {
		_, _ = io.WriteString(cmd.Stderr, f.stderr)
	}
	return p, err
}

// baseLayerRequest copies the HDR10 base layer of a Dolby Vision 8.1 file.
func baseLayerRequest(t *testing.T, id string) core.HLSRequest {
	t.Helper()
	req := remuxRequest(t, id, time.Hour)
	req.Info = mustParse(t, "mkv_dv_p8.json")
	req.Info.Duration = time.Hour
	req.Decision = Decide(req.Info, appleTV, allow(), Policy{})
	return req
}

// ffmpeg keeps running while its bitstream filter refuses every packet. The
// input fails at once, as a fault of the file, and the player's first request
// is answered from the replacement instead of being aborted.
func TestRejectedCopyMovesToTheNextSourceAtOnce(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = time.Hour
	runner := &rejectingRunner{fakeRunner: fr, stderr: strings.Repeat(rejectedPacket, rejectedCopyPackets)}
	ready := make(chan *Session, 1)
	reports := make(chan error, 4)
	var info core.MediaInfo
	s, _, _, req := startSilentCopy(t, baseLayerRequest(t, "rejected-copy"), WithRunner(runner), WithSegmentPadLimit(time.Minute),
		WithInputFailureHandler(func(_, _ string, at time.Duration, err error) {
			reports <- err
			fr.mu.Lock()
			fr.segDelay = time.Millisecond
			fr.mu.Unlock()
			if err := (<-ready).SwapInput(context.Background(), silentCopyReplacement, info, at); err != nil {
				t.Errorf("swap: %v", err)
			}
		}))
	info = req.Info
	// Beta strips this copy by unit type. The detector counts the packets any
	// bitstream filter refuses.
	mustContain(t, runner.starts[0], "-c:v copy", "filter_units=remove_types=62|63")
	ready <- s
	s.ServePlaylist(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/index.m3u8", nil))
	client := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.ServeSegment(w, mediaRequest(s, r, 0), 0)
	}))
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	get, err := http.NewRequestWithContext(ctx, http.MethodGet, client.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(get)
	if err != nil {
		t.Fatalf("the first request got no segment: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || len(body) == 0 {
		t.Fatalf("first request: status %d, %d bytes, %v", resp.StatusCode, len(body), err)
	}
	if got := argValue(fr.lastStart(), "-i"); !strings.HasPrefix(got, silentCopyReplacement) {
		t.Fatalf("segment came from %q", got)
	}
	// Playback remembers a release only for a PlaybackFileError.
	var file *core.PlaybackFileError
	if err := <-reports; !errors.Is(err, errRejectedCopy) || !errors.As(err, &file) {
		t.Fatalf("reported %v", err)
	}
	select {
	case err := <-reports:
		t.Fatalf("reported again: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestRejectedCopyReportsOnlyARunThatCannotStart(t *testing.T) {
	for _, tc := range []struct {
		name    string
		packets int32
		set     func(*Session, *run)
		want    bool
	}{
		{name: "every packet", packets: rejectedCopyPackets, want: true},
		{name: "one packet", packets: 1},
		{name: "one short of the limit", packets: rejectedCopyPackets - 1},
		{name: "has published", packets: 1000, set: func(_ *Session, r *run) { r.produced = 1 }},
		{name: "encode", packets: 1000, set: func(_ *Session, r *run) { r.spec.Decision.VideoCopy = false }},
		{name: "H.264 has its own recovery", packets: 1000, set: func(_ *Session, r *run) {
			r.spec.Info = core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
		}},
		{name: "live", packets: 1000, set: func(s *Session, _ *run) { s.liveInput = true }},
		{name: "session closed", packets: 1000, set: func(s *Session, _ *run) { s.closed = true }},
		{name: "run finished", packets: 1000, set: func(_ *Session, r *run) { r.finished = true }},
		{name: "run stopped", packets: 1000, set: func(_ *Session, r *run) { r.stopped = true }},
		{name: "stall watchdog acting", packets: 1000, set: func(_ *Session, r *run) { r.stalled = true }},
		{name: "replaced run", packets: 1000, set: func(s *Session, _ *run) { s.cur = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, _ := startSilentCopy(t, baseLayerRequest(t, "rejected-copy-guard"), WithInputFailureHandler(func(_, _ string, _ time.Duration, _ error) {}))
			s.mu.Lock()
			defer s.mu.Unlock()
			r := s.cur
			live, closed, finished, stopped := s.liveInput, s.closed, r.finished, r.stopped
			if tc.set != nil {
				tc.set(s, r)
			}
			r.rejectedPackets.Store(tc.packets)
			s.reportRejectedCopyLocked(r)
			if s.inputFailed != tc.want {
				t.Errorf("input failed = %v", s.inputFailed)
			}
			// Let the clean-up see the real state.
			s.cur, s.liveInput, s.closed, r.finished, r.stopped = r, live, closed, finished, stopped
			r.rejectedPackets.Store(0)
		})
	}
}

func TestRejectedVideoPacketLine(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(rejectedPacket), "\n")
	for _, tc := range []struct {
		line string
		want bool
	}{
		{lines[0], false}, // the filter's own two lines belong to the same packet
		{lines[1], false},
		{lines[2], true},
		{"[aost#0:1/copy @ 0x1] Error applying bitstream filters to a packet: Invalid data found when processing input", false},
		{"[vost#0:0/copy @ 0x1] Error submitting a packet to the muxer: Invalid data found when processing input", false},
	} {
		if got := rejectedVideoPacket(tc.line); got != tc.want {
			t.Errorf("rejectedVideoPacket(%q) = %v", tc.line, got)
		}
	}
}
