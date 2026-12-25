package transcode

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// The buffering period of this film names a decoder model that its SPS does not
// have, as in #1941. Players do not care, but a filter that reads those units
// refuses every keyframe, and without one no segment begins.
func TestStripDolbyVisionKeepsEveryKeyframe(t *testing.T) {
	e := newRealEnv(t)
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	if !strings.Contains(run(e.ffmpeg, "-hide_banner", "-encoders"), "libx265") {
		t.Skip("libx265 unavailable")
	}
	units := func(hrd string) [][]byte {
		path := filepath.Join(t.TempDir(), "film.hevc")
		run(e.ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24", "-t", "4", "-c:v", "libx265", "-b:v", "500k", "-x265-params",
			"keyint=24:min-keyint=24:scenecut=0:repeat-headers=1:vbv-maxrate=1000:vbv-bufsize=1000:bframes=0:log-level=error:hrd="+hrd, path)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var out [][]byte
		for _, u := range bytes.Split(data, []byte{0, 0, 1})[1:] {
			out = append(out, bytes.TrimRight(u, "\x00"))
		}
		return out
	}
	kind := func(u []byte) byte { return u[0] >> 1 & 63 }
	const vps, sps, rpu = 32, 33, 62
	plain := map[byte][]byte{}
	for _, u := range units("0") {
		plain[kind(u)] = u
	}
	var film bytes.Buffer
	for _, u := range units("1") {
		if k := kind(u); k == vps || k == sps {
			u = plain[k]
		}
		film.Write(append([]byte{0, 0, 0, 1}, u...))
		if kind(u) < vps { // a picture, and its Dolby Vision layer after it
			film.Write([]byte{0, 0, 0, 1, rpu << 1, 1, 0x19, 8, 9, 1})
		}
	}
	raw, input := filepath.Join(e.dir, "layer.hevc"), filepath.Join(e.dir, "layer.mkv")
	if err := os.WriteFile(raw, film.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	run(e.ffmpeg, "-v", "error", "-framerate", "24", "-i", raw, "-c", "copy", "-bsf:v", "setts=pts=N/24/TB:dts=N/24/TB", input)

	info := mustParse(t, "mkv_dv_p8.json")
	for container, name := range map[string]string{ContainerMPEGTS: "out.ts", ContainerFMP4: "out.mp4"} {
		spec := runSpec{Info: info, Input: input, Decision: core.Decision{Container: container, VideoCopy: true, AudioCopy: true, AudioStream: 1, StripDolbyVision: true}}
		output := filepath.Join(e.dir, name)
		run(e.ffmpeg, "-v", "error", "-i", input, "-c", "copy", "-bsf:v", argValue(buildCodecArgs(spec), "-bsf:v"), output)
		flags := run(e.ffprobe, "-v", "error", "-show_entries", "packet=flags", "-of", "csv=p=0", output)
		if got := strings.Count(flags, "K"); got != 4 {
			t.Errorf("%s: %d keyframes of 4", container, got)
		}
		left := run(e.ffmpeg, "-v", "error", "-i", output, "-c", "copy", "-bsf:v", "hevc_mp4toannexb", "-f", "hevc", "-")
		if bytes.Contains([]byte(left), []byte{0, 0, 1, rpu << 1, 1}) {
			t.Errorf("%s: the Dolby Vision layer is still there", container)
		}
	}
}
