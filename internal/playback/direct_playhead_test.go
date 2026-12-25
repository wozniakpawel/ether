package playback

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// A copy breaks while an app plays the original file. The app has read far
// ahead of the picture. The film goes on in another copy where the viewer is,
// and in the language they hear.
func TestDirectPlaySwitchKeepsPictureAndLanguage(t *testing.T) {
	const second = 2_000 // bytes of copy A
	for _, c := range []struct {
		name     string
		copies   []string
		reported time.Duration // -1: the app has not reported a position
		paused   bool
		playedOn time.Duration // since the report
		start    int64         // where the app starts to read
		from     int64         // where the app reads from after the report; 0: it went on
		want     string
		at       time.Duration
		language string // carried over; empty: the viewer's rules decide
		unknown  bool
	}{
		{name: "read ahead", copies: []string{"DUAL"}, reported: 20 * time.Second, want: "DUAL", at: 20 * time.Second, language: "fr"},
		{name: "a while after the last report", copies: []string{"DUAL"}, reported: 20 * time.Second, playedOn: 7 * time.Second, want: "DUAL", at: 27 * time.Second, language: "fr"},
		{name: "a seek the app has not reported", copies: []string{"DUAL"}, reported: 5 * time.Second, playedOn: time.Second, from: 50 * second, want: "DUAL", at: 50 * time.Second, language: "fr"},
		{name: "paused for an hour", copies: []string{"DUAL"}, reported: 20 * time.Second, paused: true, playedOn: time.Hour, want: "DUAL", at: 20 * time.Second, language: "fr"},
		{name: "no report for minutes", copies: []string{"DUAL"}, reported: 5 * time.Second, playedOn: 5 * time.Minute, want: "DUAL", at: 35 * time.Second, language: "fr"},
		{name: "report ahead of the failed read", copies: []string{"DUAL"}, reported: 59 * time.Second, playedOn: 20 * time.Second, want: "DUAL", at: 60 * time.Second, language: "fr"},
		{name: "the app reads the header again", copies: []string{"DUAL"}, reported: 20 * time.Second, from: 1, want: "DUAL", at: 20 * time.Second, language: "fr"},
		{name: "a jump back the app has not reported", copies: []string{"DUAL"}, reported: 58 * time.Second, from: 45 * second, want: "DUAL", at: 45 * time.Second, language: "fr"},
		{name: "resumed, first report not kept", copies: []string{"DUAL"}, start: 45 * second, reported: 0, playedOn: 3 * time.Second, want: "DUAL", at: 49 * time.Second, language: "fr"},
		{name: "resumed, no report yet", copies: []string{"DUAL"}, start: 45 * second, reported: -1, playedOn: 3 * time.Second, want: "DUAL", at: 48 * time.Second, language: "fr"},
		{name: "an app that never reports", copies: []string{"DUAL"}, reported: -1, playedOn: 40 * time.Second, want: "DUAL", at: 40 * time.Second, language: "fr"},
		{name: "an app that never reports, paused", copies: []string{"DUAL"}, reported: -1, playedOn: time.Hour, want: "DUAL", at: 60 * time.Second, language: "fr"},
		{name: "first copy has another language", copies: []string{"ENG", "DUAL"}, reported: 20 * time.Second, want: "DUAL", at: 20 * time.Second, language: "fr"},
		{name: "nobody knows what they hear", unknown: true, copies: []string{"DUAL"}, reported: 20 * time.Second, want: "DUAL", at: 20 * time.Second},
		{name: "no copy has the language", copies: []string{"ENG", "ENG2"}, reported: 20 * time.Second, want: "ENG", at: 20 * time.Second, language: "en"},
	} {
		t.Run(c.name, func(t *testing.T) {
			broken := mkv("A", 100*second, 100*time.Second)
			broken.AudioLanguages = []string{"en", "fr"}
			broken.setFail(60*second, 65*second, nil)
			releases := []*fakeRelease{broken}
			for i, id := range c.copies {
				r := mkv(id, int64(190_000-i*1_000), 100*time.Second)
				r.AudioLanguages = []string{"en"}
				if id == "DUAL" {
					r.AudioLanguages = []string{"en", "fr"}
				}
				releases = append(releases, r)
			}
			h := newHarness(t, releases, append([]string{"A"}, c.copies...))
			ps := h.prepare(owner, movieKey, "tv")
			french := ps.Info.Streams[releasepolicy.AudioPositionForLanguage(ps.Info, "fr")].Index
			if !c.unknown {
				h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay, AudioStream: french})
			}
			s := h.m.lookup(ps.ID)
			srv := directPlayServer(t, h.m, ps.ID)
			read := func(from, to int64) {
				t.Helper()
				if _, _, err := get(t, srv.URL, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", from, to-1)}); err != nil && to <= broken.FailFrom {
					t.Fatal(err)
				}
			}
			read(c.start, c.start+5*second)
			if c.reported >= 0 {
				h.clock.Advance(time.Second)
				s.mu.Lock()
				s.viewerPosition, s.viewerAt, s.viewerState = c.reported, h.clock.Now(), "playing"
				if c.paused {
					s.viewerState = "paused"
				}
				s.mu.Unlock()
				h.clock.Advance(c.playedOn)
				if c.from != 0 {
					h.clock.Advance(time.Millisecond)
				}
			}
			if c.reported < 0 {
				h.clock.Advance(c.playedOn)
			}
			if c.from == 0 {
				c.from = c.start + 5*second
			}
			read(c.from, 100*second)

			after, _ := h.m.Session(ps.ID)
			if after.Resolution.Release.ID != c.want || !after.RequiresRemux {
				t.Fatalf("plays %s, restart %v; want %s with a restart", after.Resolution.Release.ID, after.RequiresRemux, c.want)
			}
			if after.DirectRestartAt.Round(100*time.Millisecond) != c.at {
				t.Errorf("goes on at %s, want %s", after.DirectRestartAt, c.at)
			}
			language := ""
			for _, track := range after.Info.Streams {
				if after.RestartAudioStream != nil && track.Index == *after.RestartAudioStream {
					language = track.Language
				}
			}
			if language != c.language && !(c.want == "ENG" && language == "") {
				t.Errorf("goes on in %q, want %q", language, c.language)
			}
		})
	}
}
