package subtitles

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lifecycle"
)

// slowPlugin answers a search after a while, or never.
type slowPlugin struct {
	automaticPlugin
	answer time.Duration
	asked  atomic.Int32
}

func (p *slowPlugin) Search(ctx context.Context, title *core.Title, lang, hash string, size int64) ([]Candidate, error) {
	p.asked.Add(1)
	var answered <-chan time.Time
	if p.answer > 0 {
		answered = time.After(p.answer)
	}
	select {
	case <-answered:
		return p.automaticPlugin.Search(ctx, title, lang, hash, size)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// A first Play on a busy server: its source opens at once, so the usual wait ends
// three seconds after the request, but the search for the subtitle begins late.
func TestFirstPlayWaitsForASearchThatBeganLate(t *testing.T) {
	const second = time.Second
	for _, tc := range []struct {
		name    string
		early   time.Duration // the search that the file's tracks began, if any
		menu    time.Duration // when the menu asks for the subtitle
		answer  time.Duration
		covered bool
		leaves  time.Duration
		listed  bool
		asked   int32
	}{
		{"answer after 1.5 s", 0, 2500 * time.Millisecond, 1500 * time.Millisecond, false, 4 * second, true, 1},
		{"no answer", 0, 2500 * time.Millisecond, 0, false, 4500 * time.Millisecond, false, 1},
		{"no answer, menu very late", 0, 5 * second, 0, false, 5500 * time.Millisecond, false, 1},
		{"no answer, search in time", 0, 500 * time.Millisecond, 0, false, 3 * second, false, 1},
		{"begun with the file's tracks", second, 3200 * time.Millisecond, 1500 * time.Millisecond, false, 3200 * time.Millisecond, true, 1},
		{"subtitle in the file", 0, 2500 * time.Millisecond, 0, true, 2500 * time.Millisecond, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				plugin := &slowPlugin{answer: tc.answer}
				s := New(Options{CacheDir: dir})
				s.RegisterPluginProvider(plugin)
				var work lifecycle.Group
				defer work.Close()
				requested := time.Now()
				p := automaticFixture()
				p.AtStart = true
				if tc.covered {
					p.Streams = []core.StreamInfo{{Type: "subtitle", Codec: "srt", Language: "deu"}}
				}
				src := PreparedTrackSource{ReleaseID: "copy", Size: 100}
				if tc.early > 0 {
					time.Sleep(tc.early)
					s.PrepareTracks(t.Context(), work.Start, nil, p, src, time.Time{})
				}
				time.Sleep(tc.menu - time.Since(requested))
				p.Foreground, p.RequestedAt = true, requested
				tracks := s.PrepareTracks(t.Context(), work.Start, nil, p, src, requested.Add(3*second))
				if took := time.Since(requested); took != tc.leaves || (len(tracks) != 0) != tc.listed || plugin.asked.Load() != tc.asked {
					t.Fatalf("the menu leaves after %v with %d tracks and %d searches; want %v, %v, %d", took, len(tracks), plugin.asked.Load(), tc.leaves, tc.listed, tc.asked)
				}
			})
		})
	}
}
