package personalize

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The header is in the client's language, and names a finish time only in the
// viewer's own zone, never in the server's.
func TestMicroReasonHeaderFollowsTheViewer(t *testing.T) {
	now := time.Date(2026, 10, 14, 20, 5, 0, 0, time.UTC)
	warsaw, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		t.Fatal(err)
	}
	var zone *time.Location
	server, clock := "en-US", ""
	h := newHarness(t, func(o *Options) {
		o.Now = func() time.Time { return now }
		o.Location = time.UTC
		o.ViewerZone = func(*core.User) *time.Location { return zone }
		o.Language = func() string { return server }
		o.ClockFormat = func() string { return clock }
	})
	u := core.User{ID: 51, Username: "fan"}
	h.users.users = []core.User{u}
	for _, j := range []int{14, 15, 16, 24, 25, 26} { // Vera Villeneuve sci-fi
		h.finish(u.ID, movieKey(0, j), now.AddDate(0, 0, -j))
	}
	h.rebuild(u)
	title := h.cat.titles[movieKey(0, 27)]
	title.Runtime = 100 * time.Minute

	for _, c := range []struct {
		name, reader, server, clock string
		zone                        *time.Location
		reason, end                 string // end "" = no finish time
	}{
		{"zone unknown", "en-US", "en-US", "", nil, "Directed by Vera Villeneuve", ""},
		{"Polish, zone unknown", "pl", "en-US", "", nil, "Reżyseria: Vera Villeneuve", ""},
		{"Polish in Poland", "pl-PL,pl;q=0.9,en;q=0.8", "en-US", "12h", warsaw, "Reżyseria: Vera Villeneuve", "Koniec o 23:45"},
		{"bare language", "pl", "en-US", "", warsaw, "Reżyseria: Vera Villeneuve", "Koniec o 23:45"},
		{"American on a 24-hour server", "en_US", "pl-PL", "24h", warsaw, "Directed by Vera Villeneuve", "Ends at 11:45 PM"},
		{"client names no language", "", "pl-PL", "24h", warsaw, "Reżyseria: Vera Villeneuve", "Koniec o 23:45"},
		{"no Hungarian text yet", "hu-HU", "en-US", "", warsaw, "Directed by Vera Villeneuve", "Ends at 23:45"},
	} {
		zone, server, clock = c.zone, c.server, c.clock
		got := h.e.MicroReason(core.WithReaderLanguage(context.Background(), c.reader), &u, &title, now)
		parts := strings.Split(got.Header, " · ")
		if !got.HasMatch || !got.HasEnd || len(parts) < 2 || parts[1] != c.reason {
			t.Errorf("%s: header %q, want reason %q", c.name, got.Header, c.reason)
			continue
		}
		if polish := strings.HasPrefix(parts[0], "Zgodność "); polish != strings.HasPrefix(c.reason, "Reżyseria") {
			t.Errorf("%s: header %q mixes languages", c.name, got.Header)
		}
		if end := strings.Join(parts[2:], " · "); end != c.end {
			t.Errorf("%s: finish time %q, want %q", c.name, end, c.end)
		}
	}
}

// A language that is offered has every sentence, each with its value. Only
// the two reasons whose value is an English word are left out.
func TestHeaderTextIsComplete(t *testing.T) {
	for locale := range headerText {
		for _, text := range []string{textMatch, textEndsAt, textDirectedBy, textWrittenBy, textCreatedBy, textShotBy, textScoredBy, textWith, textPartOf, textWatched, textDecade} {
			if got := headerSentence(locale, text, "X1"); strings.Count(got, "X1") != 1 {
				t.Errorf("%s: %q = %q", locale, text, got)
			}
		}
		for _, text := range []string{textGenre, textKeyword} {
			if got := headerSentence(locale, text, "Science Fiction"); got != "" {
				t.Errorf("%s: %q = %q, want it left out", locale, text, got)
			}
		}
	}
}
