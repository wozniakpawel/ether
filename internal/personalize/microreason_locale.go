package personalize

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	"golang.org/x/text/language"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// tasteReason is one sentence about a title. Its text is the English template
// and also the key of the sentence in headerText.
type tasteReason struct {
	text, value string
}

const (
	textMatch      = "{value}% Match"
	textEndsAt     = "Ends at {value}"
	textDirectedBy = "Directed by {value}"
	textWrittenBy  = "Written by {value}"
	textCreatedBy  = "Created by {value}"
	textShotBy     = "Shot by {value}"
	textScoredBy   = "Scored by {value}"
	textWith       = "With {value}"
	textPartOf     = "Part of {value}"
	textWatched    = "Because you watched {value}"
	textDecade     = "From the {value}s you favour"
	textGenre      = "Matches your taste for {value}"
	textKeyword    = "About {value}"
)

func (r tasteReason) String() string { return fillText(r.text, r.value) }

func fillText(text, value string) string { return strings.Replace(text, "{value}", value, 1) }

// headerText is the decision header in other languages, by rowtext locale. A
// language is added by giving it every sentence of the Polish entry; until
// then its viewers read English, never half of each. textGenre and textKeyword
// are absent on purpose: their value is an English word from the catalogue, so
// a translated header leaves those two reasons out.
var headerText = map[string]map[string]string{
	"pl": {
		textMatch:      "Zgodność {value}%",
		textEndsAt:     "Koniec o {value}",
		textDirectedBy: "Reżyseria: {value}",
		textWrittenBy:  "Scenariusz: {value}",
		textCreatedBy:  "Twórca: {value}",
		textShotBy:     "Zdjęcia: {value}",
		textScoredBy:   "Muzyka: {value}",
		textWith:       "W obsadzie: {value}",
		textPartOf:     "Z serii: {value}",
		textWatched:    "Po obejrzeniu „{value}”",
		textDecade:     "Z lat {value}., które lubisz",
	},
}

// headerSentence renders one sentence for a rowtext locale, or "" when a
// translated header has to leave it out.
func headerSentence(locale, text, value string) string {
	words, translated := headerText[locale]
	if !translated {
		return fillText(text, value)
	}
	if words[text] == "" {
		return ""
	}
	return fillText(words[text], value)
}

// formatMicroHeader joins the parts that exist, e.g.
// "96% Match · Directed by Denis Villeneuve · Ends at 10:45 PM". zone is where
// the viewer is. When it is nil the finish time is left out: the server's own
// zone is wrong for a viewer in another country, and apps that show a finish
// time read it off the device's clock.
func formatMicroHeader(mr core.MicroReason, reason tasteReason, locale string, zone *time.Location, h24 bool) string {
	var parts []string
	add := func(text, value string) {
		if part := headerSentence(locale, text, value); part != "" {
			parts = append(parts, part)
		}
	}
	if mr.HasMatch {
		add(textMatch, fmt.Sprint(mr.MatchPercent))
	}
	if reason.text != "" {
		add(reason.text, reason.value)
	}
	if mr.HasEnd && zone != nil {
		add(textEndsAt, formatClock(mr.EndsAt.In(zone), h24))
	}
	return strings.Join(parts, " · ")
}

// headerLocale picks the header's language: what the client asked for, then
// the server's language.
func (e *Engine) headerLocale(reader string) string {
	server := ""
	if e.opts.Language != nil {
		server = e.opts.Language()
	}
	return rowtext.Locale(cmp.Or(reader, server))
}

// headerClock24 follows the region of the client's language ("pl" is Poland).
// The owner's format is for clients that name no language.
func (e *Engine) headerClock24(reader string) bool {
	tags, _, err := language.ParseAcceptLanguage(strings.ReplaceAll(reader, "_", "-"))
	if err == nil && len(tags) > 0 {
		if region, confidence := tags[0].Region(); confidence != language.No {
			return clockIs24h("und-" + region.String())
		}
	}
	return e.clock24()
}
