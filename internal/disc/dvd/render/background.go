package render

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/encguard"
)

// VideoBackground builds a disc.MenuBackground of kind video from a plan the
// caller obtained through disc.Disc.Playback for the menu cell (DVDTarget
// with Menu=true and the cell's sector range from the IFO). stillURL, when
// non-empty, is a poster frame shown while the video starts.
func VideoBackground(plan disc.PlaybackPlan, loop bool, stillURL string) *disc.MenuBackground {
	return &disc.MenuBackground{Kind: "video", Plan: plan, Loop: &loop, Still: stillURL}
}

// StillBackground builds a disc.MenuBackground of kind still.
func StillBackground(url string) *disc.MenuBackground {
	return &disc.MenuBackground{Kind: "still", URL: url}
}

// ExtractStillPNG decodes the first video frame of the byte range
// [start, end) of a VOB to PNG using Ether's ffmpeg. The range is copied to
// a scratch file under scratchDir (or the OS temp dir) because the source
// may be remote-backed; menu ranges are small (a few MB). The scratch file
// is removed before returning. This is pure Go driving the external ffmpeg
// binary Ether already requires; no cgo.
func ExtractStillPNG(ctx context.Context, r io.ReaderAt, start, end int64, scratchDir string) ([]byte, error) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, fmt.Errorf("render: ffmpeg unavailable: %w", err)
	}
	if end <= start {
		return nil, fmt.Errorf("render: empty still range")
	}
	f, err := os.CreateTemp(scratchDir, "dvd-menu-*.vob")
	if err != nil {
		return nil, err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := io.Copy(f, io.NewSectionReader(r, start, end-start)); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	cmd := encguard.Guard(exec.CommandContext(ctx, ffmpeg,
		"-hide_banner", "-loglevel", "error",
		"-i", name,
		"-frames:v", "1", "-f", "image2pipe", "-vcodec", "png", "-"))
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("render: ffmpeg still extract: %w (%s)", err, stderr.String())
	}
	if out.Len() == 0 {
		return nil, fmt.Errorf("render: ffmpeg produced no frame")
	}
	return out.Bytes(), nil
}
