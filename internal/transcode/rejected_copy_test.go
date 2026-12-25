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

// rejectingRunner prints stderr for its first runs and leaves them running.
// The runs after them publish.
type rejectingRunner struct {
	*fakeRunner
	stderr  string
	rejects int
}

func (f *rejectingRunner) Start(cmd Command) (Process, error) {
	rejected := f.startCount() < f.rejects
	if !rejected {
		f.mu.Lock()
		f.segDelay = time.Millisecond
		f.mu.Unlock()
	}
	p, err := f.fakeRunner.Start(cmd)
	if err == nil && rejected {
		_, _ = io.WriteString(cmd.Stderr, f.stderr)
	}
	return p, err
}

func (f *rejectingRunner) start(i int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts[i]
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

// rejectedCopySession starts a base-layer copy whose first runs have every
// video packet refused, and a client that fetches one segment.
func rejectedCopySession(t *testing.T, id string, rejects int, onFailure func(*Session, core.MediaInfo, time.Duration, error)) (*Session, *rejectingRunner, func(seg int) (int, int)) {
	t.Helper()
	fr := newFakeRunner()
	fr.segDelay = time.Hour
	runner := &rejectingRunner{fakeRunner: fr, stderr: strings.Repeat(rejectedPacket, rejectedCopyPackets), rejects: rejects}
	ready := make(chan *Session, 1)
	var info core.MediaInfo
	s, _, _, req := startSilentCopy(t, baseLayerRequest(t, id), WithRunner(runner), WithSegmentPadLimit(time.Minute),
		WithInputFailureHandler(func(_, _ string, at time.Duration, err error) {
			s := <-ready
			ready <- s
			onFailure(s, info, at, err)
		}))
	info = req.Info
	ready <- s
	s.ServePlaylist(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/index.m3u8", nil))
	fetch := func(seg int) (int, int) {
		t.Helper()
		client := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.ServeSegment(w, mediaRequest(s, r, seg), seg)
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
			t.Fatalf("segment %d: %v", seg, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("segment %d: %v", seg, err)
		}
		return resp.StatusCode, len(body)
	}
	return s, runner, fetch
}

// ffmpeg keeps running while dovi_rpu refuses every packet. The same source
// is tried once more with filter_units, which does not parse the packets.
// That run publishes, so the player's first request is answered from it, the
// source is not reported, and later runs of the session keep filter_units.
func TestRejectedDoviRPUCopyPlaysWithFilterUnits(t *testing.T) {
	_, runner, fetch := rejectedCopySession(t, "rejected-dovi-rpu", 1, func(_ *Session, _ core.MediaInfo, _ time.Duration, err error) {
		t.Errorf("reported %v", err)
	})
	if status, size := fetch(0); status != http.StatusOK || size == 0 {
		t.Fatalf("first request: status %d, %d bytes", status, size)
	}
	if n := runner.startCount(); n != 2 {
		t.Fatalf("%d runs, want the rejected one and its fallback", n)
	}
	first, fallback := runner.start(0), runner.start(1)
	mustContain(t, first, "-c:v copy", "dovi_rpu=strip=1")
	mustNotContain(t, first, "filter_units")
	mustContain(t, fallback, "-c:v copy", "filter_units=remove_types=62")
	mustNotContain(t, fallback, "dovi_rpu")
	for _, arg := range []string{"-i", "-ss", "-start_number"} {
		if got, want := argValue(fallback, arg), argValue(first, arg); got != want {
			t.Errorf("fallback %s = %q, want %q as in the first run", arg, got, want)
		}
	}
	// A seek starts a new run.
	if status, size := fetch(300); status != http.StatusOK || size == 0 {
		t.Fatalf("seek: status %d, %d bytes", status, size)
	}
	if n := runner.startCount(); n != 3 {
		t.Fatalf("%d runs after the seek", n)
	}
	mustContain(t, runner.lastStart(), "filter_units=remove_types=62")
	mustNotContain(t, runner.lastStart(), "dovi_rpu")
	time.Sleep(50 * time.Millisecond) // a late report fails the test
}

// The fallback is refused as well. The input fails at once, as a fault of
// the file, and the player's first request is answered from the replacement
// instead of being aborted.
func TestRejectedCopyMovesToTheNextSourceAfterItsFallback(t *testing.T) {
	reports := make(chan error, 4)
	_, runner, fetch := rejectedCopySession(t, "rejected-copy", 2, func(s *Session, info core.MediaInfo, at time.Duration, err error) {
		reports <- err
		if err := s.SwapInput(context.Background(), silentCopyReplacement, info, at); err != nil {
			t.Errorf("swap: %v", err)
		}
	})
	if status, size := fetch(0); status != http.StatusOK || size == 0 {
		t.Fatalf("first request: status %d, %d bytes", status, size)
	}
	if n := runner.startCount(); n != 3 {
		t.Fatalf("%d runs, want the rejected one, one fallback and the replacement", n)
	}
	first, fallback := runner.start(0), runner.start(1)
	mustContain(t, first, "-c:v copy", "dovi_rpu=strip=1")
	mustContain(t, fallback, "-c:v copy", "filter_units=remove_types=62")
	mustNotContain(t, fallback, "dovi_rpu")
	if got, want := argValue(fallback, "-i"), argValue(first, "-i"); got != want {
		t.Fatalf("fallback read %q, want the same source %q", got, want)
	}
	if got := argValue(runner.lastStart(), "-i"); !strings.HasPrefix(got, silentCopyReplacement) {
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
		// A dovi_rpu run falls back where a filter_units run reports the file.
		for _, units := range []bool{true, false} {
			t.Run(tc.name+map[bool]string{true: ", filter_units", false: ", dovi_rpu"}[units], func(t *testing.T) {
				s, fr, _, _ := startSilentCopy(t, baseLayerRequest(t, "rejected-copy-guard"), WithInputFailureHandler(func(_, _ string, _ time.Duration, _ error) {}))
				s.mu.Lock()
				defer s.mu.Unlock()
				r := s.cur
				live, closed, finished, stopped := s.liveInput, s.closed, r.finished, r.stopped
				r.spec.StripDVUnits = units
				if tc.set != nil {
					tc.set(s, r)
				}
				r.rejectedPackets.Store(tc.packets)
				s.reportRejectedCopyLocked(r)
				if want := tc.want && units; s.inputFailed != want {
					t.Errorf("input failed = %v", s.inputFailed)
				}
				fallback := tc.want && !units
				if s.stripDVUnits != fallback || (fr.startCount() == 2) != fallback {
					t.Errorf("fallback = %v with %d runs", s.stripDVUnits, fr.startCount())
				}
				if fallback {
					if s.cur == r || !s.cur.spec.StripDVUnits || s.cur.startSeg != r.startSeg {
						t.Errorf("fallback run %d at segment %d, filter_units %v", s.cur.seq, s.cur.startSeg, s.cur.spec.StripDVUnits)
					}
					return
				}
				// Let the clean-up see the real state.
				s.cur, s.liveInput, s.closed, r.finished, r.stopped = r, live, closed, finished, stopped
				r.rejectedPackets.Store(0)
			})
		}
	}
}

// Only a copy that dovi_rpu strips has a second filter to try. The Matroska
// muxer would keep the Dolby Vision configuration record that dovi_rpu drops.
func TestOnlyADoviRPUCopyFallsBackToFilterUnits(t *testing.T) {
	strip := core.Decision{Kind: core.DecisionRemux, Container: ContainerMPEGTS, VideoCopy: true, StripDolbyVision: true}
	for _, tc := range []struct {
		name string
		set  func(*runSpec)
		want bool
	}{
		{name: "MPEG-TS", want: true},
		{name: "fMP4", set: func(s *runSpec) { s.Decision.Container = ContainerFMP4 }, want: true},
		{name: "Matroska", set: func(s *runSpec) { s.Decision.Container = ContainerMatroska }},
		{name: "fMP4 that rebuilds its sets with hevc_metadata", set: func(s *runSpec) {
			s.Decision.Container = ContainerFMP4
			s.Info = core.MediaInfo{Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "hevc", InBandParameterSets: true}}}
		}},
		{name: "already filter_units", set: func(s *runSpec) { s.StripDVUnits = true }},
		{name: "Dolby Vision kept", set: func(s *runSpec) { s.Decision.StripDolbyVision = false }},
		{name: "encode", set: func(s *runSpec) { s.Decision.VideoCopy = false }},
	} {
		s := runSpec{Decision: strip}
		if tc.set != nil {
			tc.set(&s)
		}
		if got := s.stripsWithDoviRPU(); got != tc.want {
			t.Errorf("%s: stripsWithDoviRPU = %v", tc.name, got)
		}
	}
}

// The fallback changes only the filter that strips Dolby Vision. The filters
// around it that carry the parameter sets stay where they were.
func TestDolbyVisionStripFilterArgs(t *testing.T) {
	info := func(profile int, inBand bool) core.MediaInfo {
		return core.MediaInfo{Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, DolbyVision: true, DolbyVisionProfile: profile,
				InBandParameterSets: inBand, HEVCParameterSets: !inBand},
			{Index: 1, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000},
		}}
	}
	mp4 := func(profile int) core.MediaInfo {
		i := info(profile, true)
		i.Container = "mp4"
		return i
	}
	for _, tc := range []struct {
		name      string
		info      core.MediaInfo
		container string
		first     string
		fallback  string
	}{
		{"profile 8 mpegts", info(8, false), ContainerMPEGTS, "dovi_rpu=strip=1", "filter_units=remove_types=62"},
		{"profile 7 mpegts", info(7, false), ContainerMPEGTS, "dovi_rpu=strip=1,filter_units=remove_types=62|63", "filter_units=remove_types=62|63"},
		{"profile 8 mpegts from mp4", mp4(8), ContainerMPEGTS, "hevc_mp4toannexb,dovi_rpu=strip=1", "hevc_mp4toannexb,filter_units=remove_types=62"},
		{"profile 7 mpegts from mp4", mp4(7), ContainerMPEGTS, "hevc_mp4toannexb,dovi_rpu=strip=1,filter_units=remove_types=62|63", "hevc_mp4toannexb,filter_units=remove_types=62|63"},
		{"profile 8 fmp4", info(8, false), ContainerFMP4, "dovi_rpu=strip=1", "filter_units=remove_types=62"},
		{"profile 7 fmp4", info(7, false), ContainerFMP4, "dovi_rpu=strip=1,filter_units=remove_types=62|63", "filter_units=remove_types=62|63"},
		{"profile 8 fmp4 in-band sets", info(8, true), ContainerFMP4, "dovi_rpu=strip=1,hevc_metadata", "filter_units=remove_types=62,hevc_metadata"},
		{"profile 7 fmp4 in-band sets", info(7, true), ContainerFMP4, "dovi_rpu=strip=1,filter_units=remove_types=62|63,hevc_metadata", "filter_units=remove_types=62|63,hevc_metadata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := runSpec{Info: tc.info, Input: "http://127.0.0.1/in", Decision: core.Decision{
				Container: tc.container, VideoCopy: true, AudioCopy: true, AudioStream: 1, StripDolbyVision: true}}
			if got := argValue(buildCodecArgs(s), "-bsf:v"); got != tc.first {
				t.Errorf("first run -bsf:v = %q, want %q", got, tc.first)
			}
			s.StripDVUnits = true
			if got := argValue(buildCodecArgs(s), "-bsf:v"); got != tc.fallback {
				t.Errorf("fallback -bsf:v = %q, want %q", got, tc.fallback)
			}
		})
	}
	// Without Dolby Vision to strip the session's choice changes nothing.
	s := runSpec{Info: info(8, true), Input: "http://127.0.0.1/in", StripDVUnits: true, Decision: core.Decision{
		Container: ContainerFMP4, VideoCopy: true, AudioCopy: true, AudioStream: 1}}
	if got := argValue(buildCodecArgs(s), "-bsf:v"); strings.Contains(got, "filter_units") || strings.Contains(got, "dovi_rpu") {
		t.Errorf("copy that keeps Dolby Vision: -bsf:v = %q", got)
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
