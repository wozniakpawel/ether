package transcode

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestHTTPSessionContinuesActiveMuxAcrossRanges(t *testing.T) {
	fr := newFakeRunner()
	pattern := make([]byte, 251)
	for i := range pattern {
		pattern[i] = byte(i)
	}
	fr.httpPayload = bytes.Repeat(pattern, (progressiveWindow+(2<<20))/len(pattern))
	m := newTestManager(t, fr, config.Transcode{})
	hs, err := m.StartHLS(t.Context(), core.HLSRequest{
		SessionID:   "http-opening-range",
		InputURL:    "http://127.0.0.1/src",
		Info:        httpInfo(),
		Decision:    core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCodec: "aac", Container: "mkv"},
		Protocol:    core.ProtocolHTTP,
		StartOffset: 15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if starts := fr.startCount(); starts != 0 {
		t.Fatalf("session creation started %d muxes before the first GET", starts)
	}
	srv := httptest.NewServer(http.HandlerFunc(hs.(core.HTTPSession).ServeHTTP))
	t.Cleanup(srv.Close)
	get := func(rng, etag string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", rng)
		req.Header.Set("If-Range", etag)
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Body.Close() })
		return res
	}
	readAll := func(res *http.Response) []byte {
		t.Helper()
		body, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return body
	}

	const offset = 631
	probe := get("bytes=0-630", "")
	etag := probe.Header.Get("ETag")
	if probe.StatusCode != http.StatusPartialContent || etag == "" ||
		probe.Header.Get("Content-Range") != "bytes 0-630/*" || !bytes.Equal(readAll(probe), fr.httpPayload[:offset]) {
		t.Fatalf("unexpected opening probe: status %d, headers %v", probe.StatusCode, probe.Header)
	}

	active := get("bytes=631-", etag)
	if active.StatusCode != http.StatusOK || active.ContentLength != -1 ||
		active.Header.Get("Content-Range") != "" || active.Header.Get("ETag") != etag {
		t.Fatalf("expected live progressive framing: status %d, headers %v", active.StatusCode, active.Header)
	}
	const consumed = 10 << 20
	part := make([]byte, consumed)
	n, err := io.ReadFull(active.Body, part)
	_ = active.Body.Close()
	if err != nil || !bytes.Equal(part, fr.httpPayload[:consumed]) {
		t.Fatalf("live 200 did not begin at byte zero after reading %d bytes: %v", n, err)
	}

	// A disconnected reader leaves the produced bytes available past the
	// old prefix cap, even before the mux has finished.
	next := get(fmt.Sprintf("bytes=%d-%d", consumed-256, consumed-1), etag)
	if body := readAll(next); next.StatusCode != http.StatusPartialContent || next.Header.Get("ETag") != etag ||
		!bytes.Equal(body, fr.httpPayload[consumed-256:consumed]) {
		t.Fatalf("bounded continuation returned status %d and %d bytes", next.StatusCode, len(body))
	}
	full := get("", "")
	if body := readAll(full); full.StatusCode != http.StatusOK || !bytes.Equal(body, fr.httpPayload) {
		t.Fatalf("full response returned status %d and %d bytes", full.StatusCode, len(body))
	}

	// A retained suffix remains available with the original validator
	// after the ring has wrapped and the complete length is known.
	const suffix = progressiveWindow - 631
	finished := get(fmt.Sprintf("bytes=%d-", suffix), etag)
	wantRange := fmt.Sprintf("bytes %d-%d/%d", suffix, len(fr.httpPayload)-1, len(fr.httpPayload))
	if body := readAll(finished); finished.StatusCode != http.StatusPartialContent ||
		finished.Header.Get("Content-Range") != wantRange || finished.ContentLength != int64(len(fr.httpPayload)-suffix) ||
		!bytes.Equal(body, fr.httpPayload[suffix:]) {
		t.Fatalf("completed range returned status %d, range %q and %d bytes", finished.StatusCode, finished.Header.Get("Content-Range"), len(body))
	}
	if starts := fr.startCount(); starts != 1 {
		t.Fatalf("range requests started %d muxes", starts)
	}

	// An evicted finite range starts a fresh mux and serves the exact
	// requested bytes, with a validator for the replacement representation.
	replayed := get("bytes=500-630", "")
	if body := readAll(replayed); replayed.StatusCode != http.StatusPartialContent ||
		replayed.Header.Get("ETag") == etag || !bytes.Equal(body, fr.httpPayload[500:offset]) {
		t.Fatalf("evicted range returned status %d and %d bytes", replayed.StatusCode, len(body))
	}
	if starts := fr.startCount(); starts != 2 {
		t.Fatalf("evicted range left %d mux starts, want 2", starts)
	}
}

// An offset outside the available representation must not start a new mux.
func TestHTTPSessionRangeRetryRefused(t *testing.T) {
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{})
	hs, err := m.StartHLS(context.Background(), core.HLSRequest{
		SessionID:   "http-range",
		InputURL:    "http://127.0.0.1/src",
		Info:        httpInfo(),
		Decision:    core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: false, AudioCodec: "aac", Container: "mkv"},
		Protocol:    core.ProtocolHTTP,
		StartOffset: 15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	stream := hs.(core.HTTPSession)

	rec := httptest.NewRecorder()
	stream.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("initial serve: %d", rec.Code)
	}
	starts := fr.startCount()

	for _, rng := range []string{"bytes=74260014-", "bytes=1024-2048", "bytes=-4096"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Range", rng)
		stream.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("Range %q: status %d, want 416", rng, rec.Code)
		}
		if got := rec.Header().Get("X-Ether-Media-Error"); got != "" {
			t.Fatalf("Range %q on idle session marked as %q", rng, got)
		}
		if fr.startCount() != starts {
			t.Fatalf("Range %q restarted the encoder", rng)
		}
	}

	// A request from byte zero can replay the same representation.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Range", "bytes=0-")
	stream.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Range bytes=0-: status %d, want 200", rec.Code)
	}
}

func TestHTTPSessionRangeProbeDuringPlayback(t *testing.T) {
	for _, tt := range []struct {
		name, probeRange string
		copyVideo        bool
	}{
		{name: "encode", probeRange: "bytes=2996-"},
		{name: "mux", probeRange: "bytes=8388608-8388610", copyVideo: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fr := newFakeRunner()
			fr.httpPayload = bytes.Repeat([]byte{1}, 2<<20)
			m := newTestManager(t, fr, config.Transcode{HWAccel: "none"})
			hs, err := m.StartHLS(t.Context(), core.HLSRequest{
				SessionID: "playing-range", InputURL: "http://127.0.0.1/src",
				Info: httpInfo(), Decision: core.Decision{Kind: core.DecisionTranscode, VideoCopy: tt.copyVideo, VideoCodec: "h264", AudioCodec: "aac", Container: "mkv"},
				Protocol: core.ProtocolHTTP,
			})
			if err != nil {
				t.Fatal(err)
			}
			stream := hs.(core.HTTPSession)
			probe := func(want string) {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				req.Header.Set("Range", tt.probeRange)
				rec := httptest.NewRecorder()
				stream.ServeHTTP(rec, req)
				if got := rec.Header().Get("X-Ether-Media-Error"); rec.Code != http.StatusRequestedRangeNotSatisfiable || got != want {
					t.Fatalf("probe returned status %d, marker %q, want 416 and %q", rec.Code, got, want)
				}
			}
			probe("")

			ctx, cancel := context.WithCancel(t.Context())
			writer := &progressivePlaybackWriter{
				ResponseRecorder: httptest.NewRecorder(),
				writing:          make(chan struct{}), release: make(chan struct{}),
			}
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(writer.release) }) }
			defer func() {
				cancel()
				release()
			}()
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() {
					// A real HTTP server handles aborts of committed responses.
					if v := recover(); v != nil && v != http.ErrAbortHandler {
						panic(v)
					}
				}()
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
				req.Header.Set("Range", "bytes=0-")
				stream.ServeHTTP(writer, req)
			}()
			select {
			case <-writer.writing:
			case <-time.After(10 * time.Second):
				t.Fatal("playback did not write a second block")
			}
			starts := fr.startCount()
			probe("range_while_streaming")
			if fr.startCount() != starts {
				t.Fatal("range probe restarted playback")
			}

			cancel()
			probe("")
			release()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("canceled reader did not finish")
			}
			probe("")
		})
	}
}

type progressivePlaybackWriter struct {
	*httptest.ResponseRecorder
	writing chan struct{}
	release chan struct{}
	writes  int
}

func (w *progressivePlaybackWriter) Write(data []byte) (int, error) {
	w.writes++
	if w.writes == 2 {
		close(w.writing)
		<-w.release
	}
	return w.ResponseRecorder.Write(data)
}

func TestRangeStartsAfterZero(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"", false},
		{"bytes=0-", false},
		{"bytes=0-65535", false},
		{"bytes=1-", true},
		{"bytes=74260014-", true},
		{"bytes=-4096", true},
		{"bytes=0-9,100-200", false},
		{"items=5-10", false},
		{"bytes=abc-", false},
		{"garbage", false},
	} {
		if got := rangeStartsAfterZero(tc.in); got != tc.want {
			t.Errorf("rangeStartsAfterZero(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// #650 (resume audio): a progressive video-copy start must not accurate-
// seek its audio to Start while the video opens at the keyframe before
// it; the player would show that GOP silent. HLS keeps its own cuts.
func TestHTTPProgressiveCopySeekArgs(t *testing.T) {
	info := core.MediaInfo{Container: "mkv", Duration: time.Hour, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Width: 1920, Height: 1080, FrameRate: 24000.0 / 1001.0},
		{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000},
	}}
	d := core.Decision{
		Kind:            core.DecisionRemux,
		Container:       "mkv",
		VideoCopy:       true,
		AudioCodec:      "aac",
		AudioStream:     1,
		AudioChannels:   2,
		AudioSampleRate: 48000,
		SubtitleStream:  -1,
	}

	spec := baseSpec(info, d)
	spec.Protocol = core.ProtocolHTTP
	args := buildArgs(spec)
	inIdx := inputIndex(args)
	if inIdx < 0 {
		t.Fatalf("no -i in args: %v", args)
	}
	mustContain(t, args[:inIdx+1], "-noaccurate_seek -ss 200.000 -copyts -i")

	// The same copy over HLS keeps the accurate audio cut.
	spec = baseSpec(info, d)
	spec.Protocol = core.ProtocolHLS
	args = buildArgs(spec)
	inIdx = inputIndex(args)
	mustNotContain(t, args[:inIdx+1], "-noaccurate_seek")
}
