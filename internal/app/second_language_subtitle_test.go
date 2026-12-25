package app

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// subtitleViewer is one viewer's app on the subtitle fixture: a mounted
// frontend for the title's page, and a play answer without a limit of its own.
type subtitleViewer struct {
	t      *testing.T
	ctx    context.Context
	a      *App
	viewer *core.Viewer
	item   core.RatingKey
	page   mountedClient // the product's own routes
	app    mountedClient // play answers, see newUnhurriedClient
}

func newSubtitleViewer(ctx context.Context, t *testing.T, a *App, viewer *core.Viewer, item core.RatingKey) *subtitleViewer {
	t.Helper()
	return &subtitleViewer{t: t, ctx: ctx, a: a, viewer: viewer, item: item,
		page: newMountedClient(ctx, t, a, viewer, "jellyfin", "Test Player"), app: newUnhurriedClient(ctx, t, a, viewer)}
}

func (v *subtitleViewer) access() frontend.SessionAccess {
	return frontend.SessionAccess{Viewer: v.viewer, Device: core.Device{ID: "device"}, Protocol: "jellyfin"}
}

// playedCopy is what a search needs to know of the copy a play opened.
type playedCopy struct {
	release string
	source  subtitles.PreparedTrackSource
	streams []core.StreamInfo
}

func (v *subtitleViewer) copyOf(play playAnswer) playedCopy {
	v.t.Helper()
	ps, ok := v.a.playback.Session(v.a.frontends.broker.PlayIDFor(play.play))
	if !ok || ps.Resolution == nil {
		v.t.Fatal("the play has no source")
	}
	return playedCopy{release: ps.Resolution.Release.Name, streams: ps.Info.Streams,
		source: subtitles.PreparedTrackSource{ReleaseID: ps.Source.ReleaseID(), Revision: core.SourceRevision(ps), Size: ps.Source.Size()}}
}

// awaitOffers waits until the searches for the copy have an offer in each of
// the languages. It reads them as a title's page does, and as a page it starts
// those that are missing.
func (v *subtitleViewer) awaitOffers(copy playedCopy, wanted []string, languages ...string) {
	v.t.Helper()
	title, err := v.a.catalog.Get(v.ctx, v.item)
	if err != nil {
		v.t.Fatal(err)
	}
	p := subtitles.AutomaticPlayback{Title: title, Viewer: v.viewer.ID, Playing: true, Languages: wanted, Release: copy.release,
		Preferences: subtitles.Preferences{Mode: "always", Style: trackprefs.Default().SubtitleStyle}, Streams: copy.streams}
	budget := subtitles.NewAutomaticBudget(v.a.db)
	for {
		offers := v.a.subtitles.PrepareTracks(v.ctx, v.a.background.Start, budget, p, copy.source, time.Time{})
		missing := ""
		for _, language := range languages {
			if !slices.ContainsFunc(offers, func(offer core.StreamInfo) bool { return strings.HasPrefix(offer.Language, language) }) {
				missing = language
			}
		}
		if missing == "" {
			return
		}
		select {
		case <-v.ctx.Done():
			v.t.Fatalf("no offer in %s: %+v", missing, offers)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// openPage opens the title's page, which searches every wanted language of a
// copy it knows, and waits until each of them has its offer. The copy is known
// from an earlier play that looked nothing up.
func (v *subtitleViewer) openPage(wanted []string, languages ...string) {
	v.t.Helper()
	wantSubtitles(v.t, v.a, v.viewer, "en")
	earlier := v.app.play(v.item, `{"IsPlayback":true}`)
	copy := v.copyOf(earlier)
	v.report(earlier, "stopped")
	wantSubtitles(v.t, v.a, v.viewer, wanted...)
	v.page.call(http.MethodGet, "/Items/"+ids.RatingKeyGUID(v.item), "")
	v.awaitOffers(copy, wanted, languages...)
}

func (v *subtitleViewer) report(play playAnswer, state string) {
	v.t.Helper()
	if err := v.a.frontends.broker.Report(v.ctx, v.access(), play.play, frontend.Timeline{State: state, Position: time.Second, Duration: time.Minute}); err != nil {
		v.t.Fatal(err)
	}
}

// watch reports the play as running until the language's file is stored, then
// stops it.
func (v *subtitleViewer) watch(play playAnswer, language string) {
	v.t.Helper()
	ledger := subtitles.NewAutomaticBudget(v.a.db)
	for {
		v.report(play, "playing")
		if status, _ := ledger.Status(v.ctx, v.viewer.ID, v.item, language); status.Status == "attached" {
			break
		}
		select {
		case <-v.ctx.Done():
			v.t.Fatalf("the %s subtitle was never stored", language)
		case <-time.After(10 * time.Millisecond):
		}
	}
	v.report(play, "stopped")
}

func (v *subtitleViewer) wantText(play playAnswer, language, cue string) {
	v.t.Helper()
	address, ok := play.external[language]
	if !ok {
		v.t.Fatalf("%s is not listed: %+v", language, play)
	}
	if text := v.app.call(http.MethodGet, address, ""); !strings.Contains(text, cue) {
		v.t.Fatalf("%s text: %q", language, text)
	}
}

// A page that was opened first has an offer for every wanted language, so the
// first play answer lists them all without waiting: the first language is the
// default, unless the file has it, and the others are there to pick. Their files
// are fetched beside the play, and the next play needs no provider.
func TestFirstPlayListsTheOffersOfEveryWantedLanguage(t *testing.T) {
	for _, tc := range []struct {
		name      string
		first     string
		offered   []string
		downloads int32
	}{
		{"both from the provider", "nl", []string{"nl", "de"}, 2},
		{"first language in the file", "en", []string{"de"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &syncLog{}
			automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{log: log, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
				v := newSubtitleViewer(ctx, t, a, viewer, item)
				v.openPage([]string{tc.first, "de"}, tc.offered...)
				play := v.app.play(item, `{"IsPlayback":true}`)
				if play.selected != tc.first {
					t.Errorf("selected %q, want %q: %+v\n%s", play.selected, tc.first, play, subtitleLines(log))
				}
				for _, language := range tc.offered {
					v.wantText(play, language, "Automatische ondertiteling")
				}
				if strings.Contains(log.String(), "outcome=timeout") {
					t.Errorf("the answer waited\n%s", subtitleLines(log))
				}
				v.watch(play, "de")
				searches, downloads := stopProvider()
				if downloads != tc.downloads {
					t.Errorf("%d downloads, want %d", downloads, tc.downloads)
				}
				next := v.page.play(item, `{"IsPlayback":true}`)
				if next.selected != tc.first {
					t.Errorf("the next play selected %q, want %q: %+v", next.selected, tc.first, next)
				}
				if text := v.page.call(http.MethodGet, next.external["de"], ""); !strings.Contains(text, "Automatische ondertiteling") {
					t.Errorf("German on the next play: %q in %+v", text, next)
				}
				if s, d := stopProvider(); s != searches || d != downloads || s != tc.downloads {
					t.Errorf("the page's searches were not the play's, or the next play used the provider: searches %d to %d, downloads %d to %d", searches, s, downloads, d)
				}
			}})
		})
	}
}

// German is searched beside Dutch, but its provider answers only after the
// play answer has left. The answer has Dutch alone and says why. The German
// file is fetched once the play runs, and the next play lists it.
func TestSecondLanguageFoundAfterTheAnswerIsListedOnTheNextPlay(t *testing.T) {
	for _, protocol := range []core.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			held, log := newHeldBack(), &syncLog{}
			defer held.release()
			automaticSubtitleBrokerFlow(t, protocol, automaticSubtitleFixture{log: log, onSearchLanguage: func(ctx context.Context, language string) {
				if language == "de" {
					_ = held.wait(ctx)
				}
			}, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
				wantSubtitles(t, a, viewer, "nl", "de")
				c := newMountedClient(ctx, t, a, viewer, protocol, "Test Player")
				access := frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "device"}, Protocol: protocol}
				play := c.play(item, `{"IsPlayback":true}`)
				if _, ok := play.external["de"]; ok || play.selected != "nl" {
					t.Fatalf("first answer: %+v", play)
				}
				if !strings.Contains(log.String(), "language=de reason=search_still_running") {
					t.Errorf("nothing says why German is missing\n%s", subtitleLines(log))
				}
				held.release()
				ledger := subtitles.NewAutomaticBudget(a.db)
				for {
					if err := a.frontends.broker.Report(ctx, access, play.play, frontend.Timeline{State: "playing", Position: time.Second, Duration: time.Minute}); err != nil {
						t.Fatal(err)
					}
					if status, _ := ledger.Status(ctx, viewer.ID, item, "de"); status.Status == "attached" {
						break
					}
					select {
					case <-ctx.Done():
						t.Fatalf("the German subtitle was never stored\n%s", subtitleLines(log))
					case <-time.After(10 * time.Millisecond):
					}
				}
				if err := a.frontends.broker.Stop(ctx, access, play.play); err != nil {
					t.Fatal(err)
				}
				searches, downloads := stopProvider()
				next := c.play(item, `{"IsPlayback":true}`)
				if next.selected != "nl" {
					t.Errorf("the next play selected %q: %+v", next.selected, next)
				}
				if text := c.call(http.MethodGet, next.external["de"], ""); !strings.Contains(text, "Automatische ondertiteling") {
					t.Errorf("German on the next play: %q in %+v", text, next)
				}
				if s, d := stopProvider(); s != searches || d != downloads || d != 2 {
					t.Errorf("searches %d to %d, downloads %d to %d", searches, s, downloads, d)
				}
			}})
		})
	}
}

// signalledBroker ends the wait for the first language when the test says so,
// as the answer's limit does, and lists what is on the source at that moment.
type signalledBroker struct {
	unhurriedBroker
	leave <-chan struct{}
}

func (b signalledBroker) PreferredSubtitleAtStart(ctx context.Context, a frontend.SessionAccess, id, revision string) (core.StreamInfo, bool) {
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-b.leave:
			cancel()
		case <-stop:
		}
	}()
	return b.unhurriedBroker.PreferredSubtitleAtStart(wait, a, id, revision)
}

// logSignal is a log line to wait for: one that has every one of the words.
type logSignal struct {
	words  []string
	signal func()
}

// signalLog signals the log lines a test waits for.
type signalLog struct {
	*syncLog
	signals []logSignal
}

func (l signalLog) Write(p []byte) (int, error) {
	for _, line := range l.signals {
		if !slices.ContainsFunc(line.words, func(word string) bool { return !strings.Contains(string(p), word) }) {
			line.signal()
		}
	}
	return l.syncLog.Write(p)
}

// The first language's search outlasts the answer's wait. A second language
// that was found meanwhile is in the answer all the same.
func TestSecondLanguageIsListedWhenTheFirstIsLate(t *testing.T) {
	held, listed := newHeldBack(), newHeldBack()
	defer held.release()
	// A track in another language than the viewer's first one is attached.
	log := signalLog{&syncLog{}, []logSignal{{[]string{"automatic subtitle attached", "selection=additional_language"}, listed.release}}}
	automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{log: log, onSearchLanguage: func(ctx context.Context, language string) {
		if language == "nl" {
			_ = held.wait(ctx)
		}
	}, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
		wantSubtitles(t, a, viewer, "nl", "de")
		c := newUnhurriedClient(ctx, t, a, viewer, func(b unhurriedBroker) frontend.Sessions { return signalledBroker{b, listed.gone} })
		play := c.play(item, `{"IsPlayback":true}`)
		held.release()
		if _, ok := play.external["nl"]; ok || play.selected == "de" {
			t.Errorf("answer: %+v", play)
		}
		if text := c.call(http.MethodGet, play.external["de"], ""); !strings.Contains(text, "Automatische ondertiteling") {
			t.Errorf("German: %q in %+v\n%s", text, play, subtitleLines(log.syncLog))
		}
	}})
}
