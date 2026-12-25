package transcode

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// A replaced encoder's media keeps its own init section, stays unlisted until
// that init arrives, and outlives the encoder only while someone retains it.
func TestContinuousGenerationsKeepTheirInitAndOutliveTheEncoder(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	dir := filepath.Join(t.TempDir(), "output")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	e := &continuousEncoder{continuousProcess: &continuousProcess{ctx: ctx}, dir: dir, req: EncoderRequest{Source: RawFormat{Width: 1920, Height: 1080, FPSNum: 30, FPSDen: 1}, SegmentDuration: 2 * time.Second}}
	index := newContinuousSegmentIndex(e)
	e.index = index
	cache := NewLiveDVRCache(t.TempDir(), func() int64 { return 1 << 20 })
	store, err := newBudgetedContinuousStore(dir, 30, index.kick, cache, false)
	if err != nil {
		t.Fatal(err)
	}
	e.store = store
	removed := make(chan struct{})
	store.onDestroy = func() { _ = os.RemoveAll(dir); close(removed) }
	index.setStart(time.Unix(1000, 0))
	publish := func(seqs ...int64) {
		for _, seq := range seqs {
			store.put(index.ts(seq), []byte("ts"))
			store.put(index.mp4(seq), []byte("m4s"))
		}
		index.refresh()
	}
	initOf := func(id uint64) string {
		w := httptest.NewRecorder()
		index.ServeGenerationInit(w, httptest.NewRequest(http.MethodGet, "/", nil), id)
		if w.Code != http.StatusOK {
			return ""
		}
		return w.Body.String()
	}
	large := testInit("vide", 90000, 0, avc1Entry(1920, 1080, 0x64, 0, 0x28))
	small := testInit("vide", 90000, 0, avc1Entry(1280, 720, 0x64, 0, 0x28))

	index.beginGeneration(0)
	store.put(InitSegmentName, large)
	publish(0, 1)
	first := index.Since(-1, 9)
	if len(first) != 2 || first[0].Generation == 0 || first[0].Generation != first[1].Generation {
		t.Fatalf("opening run: %+v", first)
	}
	// A run that dies before publishing leaves no trace.
	index.beginGeneration(2)
	index.beginGeneration(2)
	publish(2)
	if len(index.Since(-1, 9)) != 2 {
		t.Fatal("a replacement run was listed before its init section")
	}
	store.put(InitSegmentName, small)
	index.refresh()
	all := index.Since(-1, 9)
	if len(all) != 3 || all[2].Generation == first[0].Generation || len(index.generations) != 2 {
		t.Fatalf("replacement run: %+v", all)
	}
	if !all[2].Start.Equal(all[1].Start.Add(all[1].Duration)) {
		t.Fatal("a new run broke the output clock")
	}
	if initOf(all[0].Generation) != string(large) || initOf(all[2].Generation) != string(small) {
		t.Fatal("a run was served another run's init section")
	}
	if f, ok := index.Generation(all[2].Generation); !ok || f.Height != 720 || !f.Start.Equal(all[2].Start) {
		t.Fatalf("replacement format: %+v", f)
	}
	if f, _ := index.Generation(all[0].Generation); f.Height != 1080 {
		t.Fatalf("the finished run's format changed: %+v", f)
	}

	release, ok := index.Retain()
	if !ok {
		t.Fatal("live media could not be retained")
	}
	cancel()
	store.close()
	w := httptest.NewRecorder()
	index.ServeFMP4(w, httptest.NewRequest(http.MethodGet, "/", nil), 0)
	if w.Code != http.StatusOK || w.Body.String() != "m4s" || initOf(all[0].Generation) == "" {
		t.Fatal("retained media ended with its encoder")
	}
	release()
	release()
	<-removed
	w = httptest.NewRecorder()
	index.ServeFMP4(w, httptest.NewRequest(http.MethodGet, "/", nil), 0)
	if w.Code != http.StatusNotFound {
		t.Fatal("released media is still served")
	}
	if _, ok := index.Retain(); ok {
		t.Fatal("removed media was retained again")
	}
}

// Whichever half of a segment a stopped run finished, and whatever it uploads
// afterwards, a listed segment is one run's pair with that run's tags.
func TestContinuousRunsNeverShareASegment(t *testing.T) {
	for _, first := range []string{"ts", "m4s"} {
		t.Run(first+" first", func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			e := &continuousEncoder{continuousProcess: &continuousProcess{ctx: ctx}, dir: t.TempDir(), req: EncoderRequest{Source: RawFormat{Width: 320, Height: 180, FPSNum: 30, FPSDen: 1}, SegmentDuration: 2 * time.Second}}
			index := newContinuousSegmentIndex(e)
			e.index = index
			store, err := newContinuousStore(e.dir, 8, index.kick)
			if err != nil {
				t.Fatal(err)
			}
			defer store.close()
			e.store = store
			index.setStart(time.Unix(1000, 0))
			upload := func(base, name, body string) int {
				req, _ := http.NewRequest(http.MethodPut, base+name, strings.NewReader(body))
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				res.Body.Close()
				return res.StatusCode
			}
			halves := []string{index.ts(0), index.mp4(0)}
			if first == "m4s" {
				slices.Reverse(halves)
			}
			old := store.url()
			index.beginGeneration(0)
			index.recordPolicy(0, []any{"withdrawn"})
			upload(old, InitSegmentName, string(testInit("vide", 90000, 0, avc1Entry(1920, 1080, 0x64, 0, 0x28))))
			upload(old, halves[0], "old")

			next := store.url()
			index.beginGeneration(0)
			index.recordPolicy(0, []any{"current"})
			if upload(old, halves[1], "old") != http.StatusGone || upload(old, InitSegmentName, "old") != http.StatusGone {
				t.Fatal("a stopped run could still upload")
			}
			upload(next, InitSegmentName, string(testInit("vide", 90000, 0, avc1Entry(1280, 720, 0x64, 0, 0x28))))
			upload(next, halves[1], "new")
			index.refresh()
			if listed := index.Since(-1, 9); len(listed) != 0 {
				t.Fatalf("half of each run was listed as one segment: %+v", listed)
			}
			upload(next, halves[0], "new")
			index.refresh()
			listed := index.Since(-1, 9)
			if len(listed) != 1 || !slices.Equal(listed[0].PolicyTags, []any{"current"}) {
				t.Fatalf("listed: %+v", listed)
			}
			for _, serve := range []func(http.ResponseWriter, *http.Request, int64){index.ServeTS, index.ServeFMP4} {
				w := httptest.NewRecorder()
				serve(w, httptest.NewRequest(http.MethodGet, "/", nil), 0)
				if w.Body.String() != "new" {
					t.Fatalf("served %q", w.Body.String())
				}
			}
		})
	}
}

// An encoder that dies inside a segment resumes it with later pictures. Each
// segment must carry the rating of every picture it really contains.
func TestContinuousRestartTagsThePicturesItEncodes(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection())
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	format := RawFormat{Width: 320, Height: 180, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	encoder, err := e.m.StartEncoder(ctx, EncoderRequest{Source: format, SegmentDuration: time.Second, DVRWindow: time.Minute, Decision: core.Decision{VideoCodec: "h264", AudioCodec: "aac", BitrateKbps: 500}})
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	enc := encoder.(*continuousEncoder)
	enc.currentChild().hardware = true // only a graphics encoder is replaced
	const change = 120                 // a segment boundary until the restart shifts the cuts
	picture := func(luma byte) []byte {
		b := make([]byte, format.Width*format.Height*3/2)
		for i := range b {
			b[i] = 128
			if i < format.Width*format.Height {
				b[i] = luma
			}
		}
		return b
	}
	dark, bright := picture(40), picture(200)
	origin := time.Unix(1000, 0)
	for tick := range 300 {
		f := RawFrame{Video: dark, PCM: make([]byte, 6400), PolicyTags: []any{"dark"}, OutputTime: origin.Add(format.FrameTime(int64(tick)))}
		if tick >= change {
			f.Video, f.PolicyTags = bright, []any{"bright"}
		}
		if tick == 80 {
			// Inside a segment, with the opening ones already listed.
			if _, err := enc.index.Wait(ctx, 1); err != nil {
				t.Fatal(err)
			}
			enc.currentChild().forceClose()
		}
		if err := encoder.Write(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	for last := int64(-1); last < 7; {
		segment, err := enc.index.Wait(ctx, last)
		if err != nil {
			t.Fatal(err)
		}
		last = segment.Seq
	}
	mixed := false
	for _, segment := range enc.index.Since(-1, 100) {
		body, _ := enc.store.read(enc.index.ts(segment.Seq))
		path := filepath.Join(t.TempDir(), "segment.ts")
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		raw, err := mediaproc.CommandContext(ctx, time.Minute, e.ffmpeg, "-v", "error", "-i", path, "-an", "-pix_fmt", "gray", "-f", "rawvideo", "-").Output()
		if err != nil || len(raw) == 0 {
			t.Fatalf("segment %d: %v", segment.Seq, err)
		}
		want := map[any]bool{}
		for at := format.Width * format.Height / 2; at < len(raw); at += format.Width * format.Height {
			if raw[at] < 120 {
				want["dark"] = true
			} else {
				want["bright"] = true
			}
		}
		for tag := range want {
			if !slices.Contains(segment.PolicyTags, tag) {
				t.Errorf("segment %d shows %v pictures but is tagged %v", segment.Seq, tag, segment.PolicyTags)
			}
		}
		mixed = mixed || len(want) == 2
	}
	if !mixed {
		t.Fatal("the restart did not shift the media; the test proves nothing")
	}
}

// Without rewind there is only memory: the live window and the 30 s a player may
// still take to fetch from it must all be there, and nothing more.
func TestContinuousOutputWithoutRewindKeepsItsFetchGrace(t *testing.T) {
	e := &continuousEncoder{continuousProcess: &continuousProcess{ctx: t.Context()}, dir: t.TempDir(), req: EncoderRequest{Source: RawFormat{Width: 320, Height: 180, FPSNum: 30, FPSDen: 1}, SegmentDuration: 2 * time.Second, DVRLiveWindow: 20 * time.Second, LiveSource: true}}
	index := newContinuousSegmentIndex(e)
	e.index = index
	store, err := newBudgetedContinuousStore(e.dir, index.memoryCount(), index.kick, NewLiveDVRCache(t.TempDir(), func() int64 { return 1 << 20 }), false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	e.store = store
	index.setStart(time.Unix(1000, 0))
	for n := int64(0); n < 60; n++ {
		store.put(index.ts(n), []byte("media"))
		store.put(index.mp4(n), []byte("media"))
		index.refresh()
		all := index.Since(-1, 100)
		first, last := all[0], all[len(all)-1]
		if span := last.Start.Add(last.Duration).Sub(first.Start); first.Seq > 0 && span < 50*time.Second {
			t.Fatalf("after segment %d only %s is left", n, span)
		}
		if body, _ := store.read(index.ts(first.Seq)); string(body) != "media" {
			t.Fatalf("after segment %d the oldest listed one has no media", n)
		}
	}
	// While the short opening segments are still there, nothing of the last 50 s
	// may be missing.
	kept := index.Since(-1, 100)
	first, last := kept[0], kept[len(kept)-1]
	if span := last.Start.Add(last.Duration).Sub(first.Start); span != 50*time.Second {
		t.Fatalf("kept %s, want the 20 s window and 30 s of grace", span)
	}
	for _, segment := range kept {
		for _, serve := range []func(http.ResponseWriter, *http.Request, int64){index.ServeTS, index.ServeFMP4} {
			w := httptest.NewRecorder()
			serve(w, httptest.NewRequest(http.MethodGet, "/", nil), segment.Seq)
			if w.Body.String() != "media" {
				t.Fatalf("segment %d is listed without its media", segment.Seq)
			}
		}
	}
}

// A viewer waits while an encoder starts, and a folder can take a busy disk half a
// minute. An encoder that keeps its pieces in memory makes none, and leaves what
// belongs to others in the temporary folder when it ends.
func TestContinuousEncoderNeedsNoFolder(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder nobody can write to")
	}
	e := newRealEnv(t, WithoutHWDetection())
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	other := filepath.Join(e.m.tempDir, "s-film")
	if err := os.WriteFile(other, []byte("film"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(e.m.tempDir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(e.m.tempDir, 0o700)
	format := RawFormat{Width: 320, Height: 180, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	encoder, err := e.m.StartEncoder(ctx, EncoderRequest{Source: format, SegmentDuration: time.Second, DVRWindow: time.Minute,
		DVRCache: NewLiveDVRCache(e.m.tempDir, func() int64 { return 1 << 20 }), Decision: core.Decision{VideoCodec: "h264", AudioCodec: "aac", BitrateKbps: 500}})
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	frame := RawFrame{Video: make([]byte, format.Width*format.Height*3/2), PCM: make([]byte, 6400)}
	for range 90 {
		if err := encoder.Write(ctx, frame); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := encoder.Segments().Wait(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := encoder.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(e.m.tempDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("the end of a channel took somebody else's file: %v", err)
	}
}
