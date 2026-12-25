package livetv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type continuousNotifyWriter struct {
	mu      sync.Mutex
	header  http.Header
	code    int
	buf     bytes.Buffer
	written chan struct{}
	once    sync.Once
}

func newContinuousNotifyWriter() *continuousNotifyWriter {
	return &continuousNotifyWriter{
		header:  make(http.Header),
		written: make(chan struct{}),
	}
}

func (w *continuousNotifyWriter) Header() http.Header { return w.header }
func (w *continuousNotifyWriter) WriteHeader(code int) {
	w.mu.Lock()
	if w.code == 0 {
		w.code = code
	}
	w.mu.Unlock()
}
func (w *continuousNotifyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.code == 0 {
		w.code = http.StatusOK
	}
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	if n > 0 {
		w.once.Do(func() { close(w.written) })
	}
	return n, err
}
func (w *continuousNotifyWriter) Flush() {}

func TestServeContinuousDisconnectReleasesSessionAndProviderSlot(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authenticated(r) {
			http.Error(w, "denied", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		for i := 0; ; i++ {
			if _, err := fmt.Fprintf(w, "PKT%05d", i); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}))
	defer up.Close()

	expiredCh := make(chan string, 4)
	tc := &fakeTranscoder{}
	s := testService(t, Options{
		Transcoder: tc,
		HTTPClient: up.Client(),
		SessionExpired: func(id string) {
			expiredCh <- id
		},
	})
	ctx := context.Background()
	playlist := "#EXTM3U\n#EXTINF:-1 tvg-id=\"one\",One\n" + up.URL + "/live/1.ts\n#EXTINF:-1 tvg-id=\"two\",Two\n" + up.URL + "/live/2.ts\n"
	if _, err := s.ImportSource(ctx, Source{ID: "provider", Name: "Provider", Auth: relayAuth(), Playlist: playlist}); err != nil {
		t.Fatal(err)
	}
	entry, err := s.sourceEntry(ctx, "provider")
	if err != nil {
		t.Fatal(err)
	}
	entry.limit = 1
	s.setSourceEntry("provider", entry)

	cs, err := s.Channels(ctx)
	if err != nil || len(cs) < 2 {
		t.Fatalf("channels = %d, err = %v", len(cs), err)
	}
	one, two := cs[0], cs[1]
	viewer := &core.User{ID: 1}

	first, err := s.Tune(ctx, viewer, one.ID, core.ClientCaps{
		ClientID:      "xtream-channel-one",
		HLSContainers: []string{"mpegts"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// HEAD probes must not close the session.
	headW := httptest.NewRecorder()
	if !s.ServeContinuous(headW, httptest.NewRequest(http.MethodHead, "/stream.ts", nil), first.ID, viewer) {
		t.Fatal("ServeContinuous HEAD returned false")
	}
	if headW.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", headW.Code)
	}
	if _, err := s.Session(ctx, first.ID, viewer); err != nil {
		t.Fatalf("HEAD closed live session: %v", err)
	}

	// Start a continuous GET reader and confirm the 1-connection provider blocks
	// a second channel from a distinct Xtream per-channel device ID.
	streamCtx, cancelStream := context.WithCancel(ctx)
	streamW := newContinuousNotifyWriter()
	done := make(chan bool, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/stream.ts", nil).WithContext(streamCtx)
		done <- s.ServeContinuous(streamW, req, first.ID, viewer)
	}()
	select {
	case <-streamW.written:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for continuous MPEG-TS bytes")
	}

	if _, err := s.Tune(ctx, viewer, two.ID, core.ClientCaps{ClientID: "xtream-channel-two", HLSContainers: []string{"mpegts"}}); !errors.Is(err, ErrProviderBusy) {
		t.Fatalf("second channel while first reader active: got %v, want ErrProviderBusy", err)
	}

	// Simulate client closing channel one's TCP connection on quick switch.
	cancelStream()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("ServeContinuous GET returned false")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ServeContinuous did not exit after client disconnect")
	}

	select {
	case expiredID := <-expiredCh:
		if expiredID != first.ID {
			t.Fatalf("SessionExpired got %q, want %q", expiredID, first.ID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SessionExpired did not fire on continuous disconnect")
	}

	if _, err := s.Session(ctx, first.ID, viewer); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("disconnected continuous session still active: %v", err)
	}

	// Switching to channel two must now succeed immediately without provider_busy.
	second, err := s.Tune(ctx, viewer, two.ID, core.ClientCaps{
		ClientID:      "xtream-channel-two",
		HLSContainers: []string{"mpegts"},
	})
	if err != nil {
		t.Fatalf("quick switch after continuous disconnect failed: %v", err)
	}
	if err := s.Stop(ctx, second.ID, viewer); err != nil {
		t.Fatal(err)
	}
}

func TestServeContinuousDisconnectKeepsSessionOpenWithConcurrentReader(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		for i := 0; ; i++ {
			if _, err := fmt.Fprintf(w, "PKT%05d", i); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}))
	defer up.Close()

	expiredCh := make(chan string, 2)
	s := testService(t, Options{
		Transcoder: &fakeTranscoder{},
		HTTPClient: up.Client(),
		SessionExpired: func(id string) {
			expiredCh <- id
		},
	})
	ctx := context.Background()
	ch, err := s.SaveChannel(ctx, Channel{Name: "Shared", Number: "1", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/live.ts"})
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 1}
	info, err := s.Tune(ctx, viewer, ch.ID, core.ClientCaps{ClientID: "xtream-shared", HLSContainers: []string{"mpegts"}})
	if err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithCancel(ctx)
	w1 := newContinuousNotifyWriter()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		s.ServeContinuous(w1, httptest.NewRequest(http.MethodGet, "/stream.ts", nil).WithContext(ctx1), info.ID, viewer)
	}()

	ctx2, cancel2 := context.WithCancel(ctx)
	w2 := newContinuousNotifyWriter()
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		s.ServeContinuous(w2, httptest.NewRequest(http.MethodGet, "/stream.ts", nil).WithContext(ctx2), info.ID, viewer)
	}()

	for _, w := range []*continuousNotifyWriter{w1, w2} {
		select {
		case <-w.written:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for concurrent continuous readers")
		}
	}

	// Disconnecting reader 1 must keep the session open for reader 2.
	cancel1()
	<-done1
	if _, err := s.Session(ctx, info.ID, viewer); err != nil {
		t.Fatalf("session closed while second continuous reader still active: %v", err)
	}
	select {
	case id := <-expiredCh:
		t.Fatalf("SessionExpired fired prematurely for %q", id)
	default:
	}

	// Disconnecting the final reader releases the session immediately.
	cancel2()
	<-done2
	select {
	case id := <-expiredCh:
		if id != info.ID {
			t.Fatalf("SessionExpired got %q, want %q", id, info.ID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SessionExpired did not fire after final continuous reader disconnected")
	}
}

func TestRelayPlanMPEGTSOnlyKeepsHEVCCopy(t *testing.T) {
	tc := &compatibilityTranscoder{}
	s := testService(t, Options{Transcoder: tc})
	ss := &session{
		caps: core.ClientCaps{
			VideoCodecs:   []string{"h264", "hevc"},
			AudioCodecs:   []string{"aac", "ac3", "eac3"},
			HLSContainers: []string{"mpegts"},
			MaxHeight:     4320,
			HDR10:         true,
		},
	}
	info := core.MediaInfo{
		Container: "mpegts",
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, FrameRate: 50, BitDepth: 10, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020"},
			{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000, Default: true},
		},
	}
	dec, _, steady := s.relayPlan(ss, info)
	if dec.Container != "mpegts" || !dec.VideoCopy || !dec.AudioCopy || steady {
		t.Fatalf("relayPlan for HEVC/E-AC-3 with mpegts-only caps = %+v (steady=%v), want mpegts video+audio copy", dec, steady)
	}
}
