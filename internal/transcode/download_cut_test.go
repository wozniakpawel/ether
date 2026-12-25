package transcode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// ffmpeg ends without an error when its source stops. Such a file is a sixth of
// the film and must not count as downloaded.
func TestDownloadThatWasCut(t *testing.T) {
	e := newRealEnv(t)
	e.genAt(t, "320x180", "film.mkv", 60, "-c:v", "libx264", "-preset", "ultrafast", "-g", "24", "-c:a", "aac")
	data, err := os.ReadFile(filepath.Join(e.dir, "film.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := e.m.Probe(t.Context(), e.url("film.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		lost    bool // the connection breaks at a sixth, and the address is gone
		short   bool // the source ends there and says that it is whole
		says    time.Duration
		endedAt time.Duration // the try before
		convert bool
		whole   bool
	}{
		{name: "whole", whole: true},
		{name: "the source is lost", lost: true},
		{name: "converted, the source is lost", lost: true, convert: true},
		{name: "the source is lost again at the same place", lost: true, endedAt: 10 * time.Second},
		{name: "the source ends early", short: true},
		{name: "the film is shorter than it says", says: 90 * time.Second},
		{name: "the film is shorter than it says, for the second time", says: 90 * time.Second, endedAt: 60 * time.Second, whole: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gone atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				film := data
				if tc.short {
					film = data[:len(data)/6]
				}
				if gone.Load() {
					w.WriteHeader(http.StatusGone)
					return
				}
				if !tc.lost {
					http.ServeContent(w, r, "film.mkv", time.Time{}, bytes.NewReader(film))
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(film)))
				_, _ = w.Write(film[:len(film)/6])
				gone.Store(true)
				panic(http.ErrAbortHandler)
			}))
			defer srv.Close()
			d, err := e.m.NewDownloadRemuxer(config.Downloads{})
			if err != nil {
				t.Fatal(err)
			}
			req := core.DownloadRemuxRequest{InputURL: srv.URL, Info: *info, AudioStream: -1, EndedAt: tc.endedAt}
			if tc.says > 0 {
				req.Info.Duration = tc.says
			}
			if tc.convert {
				req.Options.MaxHeight = 90
			}
			path, _, err := d.RemuxDownload(t.Context(), req, nil)
			if tc.whole {
				if err != nil {
					t.Fatal(err)
				}
				if got, err := e.m.Probe(t.Context(), path); err != nil || got.Duration < 59*time.Second {
					t.Fatalf("the file lasts %v, %v", got, err)
				}
				d.ReleaseDownload(path)
				return
			}
			var source *core.DownloadSourceError
			if !errors.As(err, &source) {
				t.Fatalf("%q, %v; want an error that the source stopped", path, err)
			}
			if honest := tc.says > 0; (source.EndedAt > 55*time.Second) != honest || !honest && source.EndedAt != 0 {
				t.Errorf("ended at %v without a failed read", source.EndedAt)
			}
			if left, _ := filepath.Glob(filepath.Join(d.dir, "dl-*")); d.UsedBytes() != 0 || len(left) != 0 {
				t.Errorf("%d bytes and %v stay behind", d.UsedBytes(), left)
			}
		})
	}
}

// An encoder that fails says "Input/output error" as well. Its source is fine, and
// opening that anew would make the same file fail once more.
func TestDownloadWhoseEncoderFailed(t *testing.T) {
	for _, tc := range []struct {
		says   string
		source bool
	}{
		{"[in#0 @ 0x5] Error during demuxing: Input/output error\n", true},
		{"[hevc_qsv @ 0x5] Error submitting video frame to the encoder\nError encoding a frame: Input/output error\n", false},
		{"[vost#0:0/h264_vaapi @ 0x6] Error submitting a frame to the encoder: Input/output error\n", false},
	} {
		fr := newFakeRunner()
		fr.runFunc = func(_ context.Context, cmd Command) error {
			if !hasArg(cmd.Args, "-movflags") {
				return errUnhandled
			}
			_, _ = io.WriteString(cmd.Stderr, tc.says)
			return errors.New("exit status 251")
		}
		info := downloadInfo()
		info.Streams[0].Codec = "av1" // has to be converted
		_, _, err := newDownloadRemuxer(t, fr, config.Downloads{}).RemuxDownload(t.Context(), core.DownloadRemuxRequest{InputURL: "http://x", Info: info, AudioStream: -1}, nil)
		if err == nil || errors.As(err, new(*core.DownloadSourceError)) != tc.source {
			t.Errorf("%q: %v; the source's fault: want %v", tc.says, err, tc.source)
		}
	}
}
