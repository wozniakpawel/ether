package transcode

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestStoredPreviewReplacesExtraction(t *testing.T) {
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 320, 180)), nil); err != nil {
		t.Fatal(err)
	}
	var frames []BIFFrame
	for at := time.Duration(0); at < 2*time.Minute; at += 10 * time.Second {
		frames = append(frames, BIFFrame{Time: at, JPEG: frame.Bytes()})
	}
	full, err := MarshalBIF(frames)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		file   []byte
		remote bool
		stored bool
	}{
		"complete":      {file: full, stored: true},
		"missing":       {},
		"damaged":       {file: full[:80]},
		"remote source": {file: full, remote: true},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "index-sd.bif")
			if tc.file != nil {
				if err := os.WriteFile(path, tc.file, 0600); err != nil {
					t.Fatal(err)
				}
			}
			runner := &previewBatchRunner{}
			cache := t.TempDir()
			store := NewThumbnails(ThumbOptions{Runner: runner, FFmpeg: "ffmpeg", CacheDir: cache, OnDemand: true,
				PreviewInput:  func(_ context.Context, input string) (string, func(), error) { return input, func() {}, nil },
				StoredPreview: func(string) string { return path }})
			t.Cleanup(func() { _ = store.Close() })
			src := core.TrickplaySource{ReleaseID: "key", InputURL: "http://example.test/video",
				Info: core.MediaInfo{Duration: 2 * time.Minute}, LocalLifetime: context.Background()}
			if tc.remote {
				src.LocalLifetime = nil
			}
			if got := store.StoredTrickplayIndex(src); (got == path) != tc.stored || !tc.stored && got != "" {
				t.Fatalf("stored index = %q", got)
			}
			src.Request = &core.TrickplayRequest{Coarse: true}
			store.RequestTrickplay(context.Background(), src)
			store.wg.Wait()
			if extracted := len(runner.commands) > 0; extracted == tc.stored {
				t.Fatalf("extraction ran = %t", extracted)
			}
			if !tc.stored {
				return
			}
			// A coarse request also makes the 10-second frames available.
			state, _ := store.TrickplayState("key", src.Info.Duration)
			snap, _ := store.TrickplaySheetSnapshot("key", src.Info.Duration, 0, 12)
			if state.CoverageUntil != src.Info.Duration || snap.Fallback {
				t.Fatalf("coverage %s, fallback %t", state.CoverageUntil, snap.Fallback)
			}
			// The original file stays the only copy.
			if saved, _ := os.ReadDir(cache); len(saved) != 0 {
				t.Fatalf("stored preview was copied to the cache: %v", saved)
			}
		})
	}
}

// Other programs choose their own interval. Every slot of Ether's gets the
// frame shown there, and frames between slots take no memory.
func TestStoredPreviewIntervals(t *testing.T) {
	const duration = 2 * time.Minute
	for _, interval := range []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 4 * time.Second, 7 * time.Second, 10 * time.Second} {
		t.Run(interval.String(), func(t *testing.T) {
			var frames []BIFFrame
			for at := time.Duration(0); at < duration; at += interval {
				var frame bytes.Buffer
				img := image.NewRGBA(image.Rect(0, 0, 16, 16+int(at/time.Second))) // the height tells the time
				if err := jpeg.Encode(&frame, img, nil); err != nil {
					t.Fatal(err)
				}
				frames = append(frames, BIFFrame{Time: at, JPEG: frame.Bytes()})
			}
			raw, err := MarshalBIF(frames)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "index-sd.bif")
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			runner := &previewBatchRunner{}
			store := NewThumbnails(ThumbOptions{Runner: runner, FFmpeg: "ffmpeg", OnDemand: true,
				PreviewInput:  func(_ context.Context, input string) (string, func(), error) { return input, func() {}, nil },
				StoredPreview: func(string) string { return path }})
			t.Cleanup(func() { _ = store.Close() })
			store.RequestTrickplay(t.Context(), core.TrickplaySource{ReleaseID: "key", InputURL: "http://example.test/video",
				Info: core.MediaInfo{Duration: duration}, LocalLifetime: t.Context(), Request: &core.TrickplayRequest{Coarse: true}})
			store.wg.Wait()
			if len(runner.commands) != 0 || store.frameCount("key") != 12 {
				t.Fatalf("%d extractions, %d frames kept, want 0 and 12", len(runner.commands), store.frameCount("key"))
			}
			for slot := time.Duration(0); slot < duration; slot += 10 * time.Second {
				frame, _ := store.TrickplayFrame("key", slot)
				cfg, err := jpeg.DecodeConfig(bytes.NewReader(frame))
				if err != nil {
					t.Fatalf("slot %s: %v", slot, err)
				}
				if shown := time.Duration(cfg.Height-16) * time.Second; shown > slot || slot-shown >= interval {
					t.Fatalf("slot %s shows %s", slot, shown)
				}
			}
		})
	}
}

// The film is read once per playback to find its stored preview, however many
// sheets are asked for. A preview that is made meanwhile is still found.
func TestStoredPreviewReadsTheFilmOnce(t *testing.T) {
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 320, 180)), nil); err != nil {
		t.Fatal(err)
	}
	full, err := MarshalBIF([]BIFFrame{{JPEG: frame.Bytes()}, {Time: 10 * time.Second, JPEG: frame.Bytes()}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "index-sd.bif")
	looks := 0
	store := NewThumbnails(ThumbOptions{Runner: &previewBatchRunner{}, FFmpeg: "ffmpeg", CacheDir: t.TempDir(), OnDemand: true,
		PreviewInput:  func(_ context.Context, input string) (string, func(), error) { return input, func() {}, nil },
		StoredPreview: func(string) string { looks++; return path }})
	t.Cleanup(func() { _ = store.Close() })
	play := func() (core.TrickplaySource, context.CancelFunc) {
		life, stop := context.WithCancel(t.Context())
		return core.TrickplaySource{ReleaseID: "key", InputURL: "http://example.test/video", Info: core.MediaInfo{Duration: time.Hour}, LocalLifetime: life}, stop
	}
	src, stop := play()
	for sheet := range 5 {
		src.Request = &core.TrickplayRequest{Start: time.Duration(sheet) * 2 * time.Minute, Slots: 12}
		store.RequestTrickplay(t.Context(), src)
		store.wg.Wait()
	}
	if got := store.StoredTrickplayIndex(src); got != "" || looks != 1 {
		t.Fatalf("index %q after %d reads of the film, want none after 1", got, looks)
	}
	if err := os.WriteFile(path, full, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := store.StoredTrickplayIndex(src); got != path || looks != 1 {
		t.Fatalf("index %q after %d reads of the film, want the new one after 1", got, looks)
	}
	stop()
	next, stopNext := play()
	defer stopNext()
	if got := store.StoredTrickplayIndex(next); got != path || looks != 2 || len(store.storedPaths) != 1 {
		t.Fatalf("the next playback: index %q, %d reads, %d remembered", got, looks, len(store.storedPaths))
	}
}
