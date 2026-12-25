package app

import (
	"testing"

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
