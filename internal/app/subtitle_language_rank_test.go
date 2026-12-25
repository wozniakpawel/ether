package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// A regional track belongs to the viewer's first language: pt-BR is Portuguese.
func TestPrimarySubtitleLanguageMatchesRegions(t *testing.T) {
	for _, tc := range []struct {
		languages  []string
		remembered string
		track      string
		primary    bool
	}{
		{[]string{"pt", "en"}, "", "pt-BR", true},
		{[]string{"pt", "en"}, "", "por", true},
		{[]string{"pt", "en"}, "", "en", false},
		{[]string{"", "nl", "de"}, "", "nl", true},
		{[]string{"nl", "de"}, "de", "de", true},
		{[]string{"nl", "de"}, "de", "nl", false},
		{nil, "", "nl", false},
	} {
		p := subtitles.AutomaticPlayback{Languages: tc.languages}
		if tc.remembered != "" {
			p.Remembered = &trackprefs.Choice{Language: tc.remembered}
		}
		if got := isPrimarySubtitleLanguage(p, tc.track); got != tc.primary {
			t.Errorf("%v remembered %q: %s primary = %t, want %t", tc.languages, tc.remembered, tc.track, got, tc.primary)
		}
	}
}

// Beside a choice made by hand, only a language the viewer ranks below the
// chosen track's may be stored without being picked.
func TestRanksBelowChosenSubtitle(t *testing.T) {
	streams := []core.StreamInfo{{Index: 0, Type: "video"}, {Index: 3, Type: "subtitle", Language: "en"}, {Index: 4, Type: "subtitle", Language: "nl"}}
	for _, tc := range []struct {
		languages []string
		chosen    int
		lang      string
		below     bool
	}{
		{[]string{"es", "nl", "de"}, 4, "de", true},
		{[]string{"es", "nl", "de"}, 4, "es", false},
		{[]string{"es", "nl", "de"}, 4, "nl", false},
		{[]string{"es", "nl", "de"}, -1, "de", false}, // subtitles are off
		{[]string{"pl", "de"}, 3, "pl", false},        // the chosen English is not on the viewer's list
		{[]string{"pl", "de"}, 3, "de", false},
		{[]string{"en", "pt"}, 3, "pt-BR", true},
		{[]string{"es", "nl", "de"}, 9, "de", false}, // no such track
	} {
		p := subtitles.AutomaticPlayback{Languages: tc.languages, Streams: streams}
		if got := ranksBelowChosenSubtitle(p, tc.chosen, tc.lang); got != tc.below {
			t.Errorf("%v with track %d on: %s below = %t, want %t", tc.languages, tc.chosen, tc.lang, got, tc.below)
		}
	}
}
