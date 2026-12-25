package transcode

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// countingEncoderInput reports how much source data the encoder was given.
type countingEncoderInput struct {
	*testEncoderInput
	written atomic.Int64
}

func (l *countingEncoderInput) EncoderInputWritten() int64 { return l.written.Load() }

const silentCopyReplacement = "http://127.0.0.1:1/source/b"

// silentCopySession starts an MPEG-TS copy whose ffmpeg runs but publishes
// nothing: the fake muxer never gets to its first segment.
func silentCopySession(t *testing.T, id string, opts ...Option) (*Session, *fakeRunner, *countingEncoderInput, core.HLSRequest) {
	t.Helper()
	return startSilentCopy(t, remuxRequest(t, id, time.Hour), opts...)
}

func startSilentCopy(t *testing.T, req core.HLSRequest, opts ...Option) (*Session, *fakeRunner, *countingEncoderInput, core.HLSRequest) {
	t.Helper()
	fr := newFakeRunner()
	fr.segDelay = time.Hour
	m := newTestManager(t, fr, config.Transcode{HWAccel: "none"}, append([]Option{WithSegmentPadLimit(1200 * time.Millisecond)}, opts...)...)
	req.Decision.Container = ContainerMPEGTS
	req.Info.BitrateKbps = 8000 // 1 MB per second of film
	lease := &countingEncoderInput{testEncoderInput: newTestEncoderInput(req.InputURL, false)}
	lease.allowed[silentCopyReplacement] = true
	t.Cleanup(lease.SealInput)
	req.InputLease = lease
	hs, _, err := m.StartHLSOwned(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return hs.(*Session), fr, lease, req
}

// The source delivers, ffmpeg runs and no segment ever appears (#1941). The
// request that gives up reports the input once, and the player's next request
// for the same segment is answered from the replacement source.
func TestSilentCopyMovesToTheNextSource(t *testing.T) {
	var s *Session
	var fr *fakeRunner
	var req core.HLSRequest
	var reports atomic.Int32
	recovering, swap := make(chan string, 4), make(chan struct{})
	s, fr, lease, req := silentCopySession(t, "silent-copy", WithInputFailureHandler(func(_, input string, at time.Duration, _ error) {
		reports.Add(1)
		recovering <- input
		<-swap
		fr.mu.Lock()
		fr.segDelay = time.Millisecond
		fr.mu.Unlock()
		if err := s.SwapInput(context.Background(), silentCopyReplacement, req.Info, at); err != nil {
			t.Errorf("swap: %v", err)
		}
	}))
	s.ServePlaylist(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/index.m3u8", nil))
	client := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.ServeSegment(w, mediaRequest(s, r, 0), 0)
	}))
	defer client.Close()
	lease.written.Add(100 << 20)

	resp, err := http.Get(client.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil {
		t.Fatal("the request without a segment ended as a finished response")
	}
	select {
	case input := <-recovering:
		if input != req.InputURL {
			t.Fatalf("reported %q, want the silent source", input)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a copy that published nothing was not reported as an input failure")
	}

	time.AfterFunc(100*time.Millisecond, func() { close(swap) })
	resp, err = http.Get(client.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || len(body) == 0 {
		t.Fatalf("retry during the source change: status %d, %d bytes, %v", resp.StatusCode, len(body), err)
	}
	if got := argValue(fr.lastStart(), "-i"); !strings.HasPrefix(got, silentCopyReplacement) {
		t.Fatalf("segment came from %q", got)
	}
	if n := reports.Load(); n != 1 {
		t.Fatalf("input reported %d times", n)
	}
}

// Everything that can keep a healthy source waiting must not report it.
func TestSilentCopyReportsOnlyADeliveredSilentCopy(t *testing.T) {
	const film = 20 << 20 // well over the 1.2 s of film the limit asks for
	for _, tc := range []struct {
		name  string
		given int64
		set   func(*Session, *run)
		want  int
	}{
		{name: "silent copy, asked twice", given: film, want: 1},
		{name: "has published", given: film, set: func(_ *Session, r *run) { r.produced = 1 }},
		{name: "encode", given: film, set: func(_ *Session, r *run) { r.spec.Decision.VideoCopy = false }},
		{name: "slow source", given: 1 << 20},
		{name: "bytes of an earlier run", given: film, set: func(s *Session, r *run) { r.copyInput = trackCopyInput(s.inputLease) }},
		{name: "unknown delivery", given: film, set: func(_ *Session, r *run) { r.copyInput = copyInput{} }},
		{name: "unknown bitrate", given: film, set: func(_ *Session, r *run) { r.spec.Info = core.MediaInfo{} }},
		{name: "player paused", given: film, set: func(s *Session, _ *run) { s.pausedAt.Store(1) }},
		{name: "encoder paused", given: film, set: func(_ *Session, r *run) { r.paused = true }},
		{name: "stall watchdog acting", given: film, set: func(_ *Session, r *run) { r.stalled = true }},
		{name: "source stall being handled", given: film, set: func(s *Session, _ *run) {
			s.stalledInput = stalledEncoderInput{url: s.input, seekAt: s.recoverySeekAt, pending: func() bool { return true }}
		}},
		{name: "run finished", given: film, set: func(_ *Session, r *run) { r.finished = true }},
		{name: "run stopped", given: film, set: func(_ *Session, r *run) { r.stopped = true }},
		{name: "live", given: film, set: func(s *Session, _ *run) { s.liveInput = true }},
		{name: "session closed", given: film, set: func(s *Session, _ *run) { s.closed = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reports := make(chan error, 4)
			s, _, lease, _ := silentCopySession(t, "silent-copy-guard", WithInputFailureHandler(func(_, _ string, _ time.Duration, err error) {
				reports <- err
			}))
			lease.written.Add(tc.given)
			s.mu.Lock()
			r := s.cur
			live, closed := s.liveInput, s.closed
			finished, stopped := r.finished, r.stopped
			if tc.set != nil {
				tc.set(s, r)
			}
			s.mu.Unlock()
			s.reportSilentCopy()
			s.mu.Lock()
			failed := s.inputFailed
			s.failErr = nil
			s.mu.Unlock()
			s.reportSilentCopy()
			s.mu.Lock()
			again := s.failErr
			s.liveInput, s.closed = live, closed // let the clean-up see the real state
			r.finished, r.stopped = finished, stopped
			s.mu.Unlock()
			if failed != (tc.want > 0) {
				t.Fatalf("input failed = %v", failed)
			}
			if again != nil {
				t.Fatalf("second request set the failure again: %v", again)
			}
			for range tc.want {
				select {
				case err := <-reports:
					if !errors.Is(err, errSilentCopy) {
						t.Fatalf("reported %v", err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("not reported")
				}
			}
			select {
			case err := <-reports:
				t.Fatalf("reported again: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
		})
	}
}
