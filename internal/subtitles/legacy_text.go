package subtitles

// Older Polish subtitle formats. Napisy24 and NapiProjekt still serve many
// files as MicroDVD (frame numbers), MPL2 (tenths of a second) or TMPlayer
// (one start time per line), usually in Windows-1250. legacySubtitleSRT turns
// those into SubRip so the normal normalise and cache pipeline can read them.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	legacyMPL2     = regexp.MustCompile(`^\[(\d+)\]\[(\d*)\](.*)$`)
	legacyMicroDVD = regexp.MustCompile(`^\{(\d+)\}\{(\d*)\}(.*)$`)
	legacyTMPlayer = regexp.MustCompile(`^(\d{1,2}):(\d{2}):(\d{2})[:=](.*)$`)
	// legacyStyle matches MicroDVD control codes such as {y:i} or {c:$0000ff}.
	legacyStyle = regexp.MustCompile(`\{[a-zA-Z]:[^}]*\}`)
)

// legacyMaxCues caps the cues read from one file. Real films have a few
// thousand; more means a broken or hostile file.
const legacyMaxCues = 50000

var errLegacyTooLarge = errors.New("subtitle too large")

// legacyMaxCue is the latest time a cue may start. Later times come from
// broken lines and are dropped rather than wrapped.
const legacyMaxCue = 100 * time.Hour

type legacyCue struct {
	start, end time.Duration
	text       string
}

// legacySubtitleSRT converts UTF-8 text in one of the old formats to SubRip.
// fps is the frame rate for MicroDVD when the file does not declare one on
// its first line; 0 means unknown. SubRip input is returned unchanged.
func legacySubtitleSRT(text string, fps float64) (string, bool) {
	text = strings.TrimPrefix(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "\ufeff")
	if strings.Contains(text, "-->") {
		return text, true
	}
	lines := strings.Split(text, "\n")
	for _, parse := range []func([]string, float64) ([]legacyCue, bool, error){legacyParseMPL2, legacyParseMicroDVD, legacyParseTMPlayer} {
		cues, ok, err := parse(lines, fps)
		if err != nil {
			return "", false
		}
		if ok {
			cues = legacyFix(cues)
			if len(cues) == 0 {
				return "", false
			}
			out, err := legacyRender(cues)
			return out, err == nil
		}
	}
	return "", false
}

// normalizeDownload is NormalizeLang for a provider's file, which may also be in
// one of the old formats. MicroDVD without its own frame rate uses the rate
// the provider lists, or the playing file's when the subtitle matches its hash.
func normalizeDownload(ctx context.Context, raw []byte, c Candidate) (srt, vtt string, err error) {
	if srt, vtt, err = NormalizeLang(raw, c.Language); err == nil {
		return srt, vtt, nil
	}
	fps := c.FPS
	if fps == 0 && c.HashMatch {
		fps = automaticFPS(ctx)
	}
	text, ok := legacySubtitleSRT(toUTF8Lang(raw, c.Language), fps)
	if !ok {
		return "", "", err
	}
	return NormalizeLang([]byte(text), c.Language)
}

// legacyLine turns "|" line breaks and a leading "/" (italics) into SubRip text.
func legacyLine(s string) string {
	parts := strings.Split(strings.TrimSpace(legacyStyle.ReplaceAllString(s, "")), "|")
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if strings.HasPrefix(p, "/") {
			p = "<i>" + strings.TrimSpace(p[1:]) + "</i>"
		}
		parts[i] = p
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func legacyParseMPL2(lines []string, _ float64) ([]legacyCue, bool, error) {
	var cues []legacyCue
	for _, l := range lines {
		m := legacyMPL2.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		if len(cues) >= legacyMaxCues {
			return nil, true, errLegacyTooLarge
		}
		cues = append(cues, legacyCue{start: legacyTenths(m[1]), end: legacyTenths(m[2]), text: legacyLine(m[3])})
	}
	return cues, len(cues) > 0, nil
}

func legacyTenths(s string) time.Duration {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n > int64(legacyMaxCue/(100*time.Millisecond)) {
		return legacyMaxCue + 1
	}
	return time.Duration(n) * 100 * time.Millisecond
}

// legacyParseMicroDVD reads frame-numbered lines. A first line "{1}{1}23.976"
// declares the frame rate; otherwise fps is used. Without either, the file is
// recognised but cannot be timed.
func legacyParseMicroDVD(lines []string, fps float64) ([]legacyCue, bool, error) {
	type frameCue struct {
		start, end int64
		text       string
	}
	var frames []frameCue
	declared := 0.0
	seen := false
	for _, l := range lines {
		m := legacyMicroDVD.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		seen = true
		if len(frames) == 0 && declared == 0 {
			if f, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(m[3]), ",", "."), 64); err == nil && f > 10 && f < 100 {
				declared = f
				continue
			}
		}
		start, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			continue
		}
		if len(frames) >= legacyMaxCues {
			return nil, true, errLegacyTooLarge
		}
		end, _ := strconv.ParseInt(m[2], 10, 64)
		frames = append(frames, frameCue{start, end, legacyLine(m[3])})
	}
	if !seen {
		return nil, false, nil
	}
	if declared > 0 {
		fps = declared
	}
	if fps <= 0 {
		return nil, true, nil
	}
	at := func(n int64) time.Duration {
		d := math.Round(float64(n) / fps * float64(time.Second))
		if d > float64(legacyMaxCue) {
			return legacyMaxCue + 1
		}
		return time.Duration(d)
	}
	cues := make([]legacyCue, 0, len(frames))
	for _, f := range frames {
		cues = append(cues, legacyCue{start: at(f.start), end: at(f.end), text: f.text})
	}
	return cues, true, nil
}

func legacyParseTMPlayer(lines []string, _ float64) ([]legacyCue, bool, error) {
	var cues []legacyCue
	for _, l := range lines {
		m := legacyTMPlayer.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		if len(cues) >= legacyMaxCues {
			return nil, true, errLegacyTooLarge
		}
		h, _ := strconv.Atoi(m[1])
		mi, _ := strconv.Atoi(m[2])
		s, _ := strconv.Atoi(m[3])
		start := time.Duration(h)*time.Hour + time.Duration(mi)*time.Minute + time.Duration(s)*time.Second
		cues = append(cues, legacyCue{start: start, text: legacyLine(m[4])})
	}
	return cues, len(cues) > 0, nil
}

// legacyFix drops empty and broken cues and fills missing end times: up to the
// next cue, at most five seconds.
func legacyFix(cues []legacyCue) []legacyCue {
	out := make([]legacyCue, 0, len(cues))
	for i, c := range cues {
		if c.text == "" || c.start > legacyMaxCue {
			continue
		}
		if c.end > legacyMaxCue {
			c.end = 0
		}
		if c.end <= c.start {
			c.end = c.start + 5*time.Second
			if i+1 < len(cues) && cues[i+1].start > c.start && cues[i+1].start < c.end {
				c.end = cues[i+1].start
			}
		}
		out = append(out, c)
	}
	return out
}

// legacyRender writes SubRip and fails once the output passes
// maxSubtitleBytes: short cues expand, so a file under the download limit can
// convert to far more.
func legacyRender(cues []legacyCue) (string, error) {
	ts := func(d time.Duration) string {
		ms := d.Milliseconds()
		return fmt.Sprintf("%02d:%02d:%02d,%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
	}
	var b strings.Builder
	for i, c := range cues {
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n\n", i+1, ts(c.start), ts(c.end), c.text)
		if b.Len() > maxSubtitleBytes {
			return "", errLegacyTooLarge
		}
	}
	return b.String(), nil
}
