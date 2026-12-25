package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

func (v *subtitleViewer) reportTrack(play playAnswer, number int) {
	v.t.Helper()
	if err := v.a.frontends.broker.Report(v.ctx, v.access(), play.play, frontend.Timeline{State: "playing", Position: time.Second, Duration: time.Minute, SubtitleStreamIndex: &number}); err != nil {
		v.t.Fatal(err)
	}
}

func (v *subtitleViewer) intent() sessions.SubtitleIntent {
	v.t.Helper()
	intent, err := sessions.NewSubtitleIntents(v.a.db).Snapshot(v.ctx, v.viewer.ID, v.item)
	if err != nil {
		v.t.Fatal(err)
	}
	return intent
}

// pickDutch plays the title with one wanted language, turns the subtitle off and
// picks it by hand. It returns the track's number.
func (v *subtitleViewer) pickDutch() int {
	v.t.Helper()
	wantSubtitles(v.t, v.a, v.viewer, "nl")
	play := v.app.play(v.item, `{"IsPlayback":true}`)
	if _, ok := play.external["nl"]; !ok || play.selected != "nl" {
		v.t.Fatalf("the first play selected %q: %+v", play.selected, play)
	}
	dutch := play.number["nl"]
	v.reportTrack(play, -1)
	v.reportTrack(play, dutch)
	if !v.intent().Manual {
		v.t.Fatal("the pick was not stored")
	}
	v.watch(play, "nl")
	return dutch
}

// After a pick by hand, the next play's answer lists the wanted languages that
// were missing, also one the viewer ranks above the picked one. The picked track
// stays the default, on this play and on later ones: the file of a language
// that ranks above it is fetched only when the viewer picks that track. Nothing
// is selected or stored for the viewer.
func TestManualPickStillListsMissingLanguages(t *testing.T) {
	log := &syncLog{}
	automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{log: log, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
		v := newSubtitleViewer(ctx, t, a, viewer, item)
		dutch := v.pickDutch()
		before := v.intent()
		v.openPage([]string{"es", "nl", "de"}, "es", "de")
		play := v.app.play(item, `{"IsPlayback":true}`)
		for _, language := range []string{"es", "de"} {
			if _, ok := play.external[language]; !ok {
				t.Errorf("%s is not listed beside the picked track: %+v\n%s", language, play, subtitleLines(log))
			}
		}
		if play.selected != "nl" || play.number["nl"] != dutch {
			t.Errorf("selected %q, want the picked Dutch track: %+v", play.selected, play)
		}
		if strings.Contains(log.String(), "outcome=timeout") {
			t.Errorf("the answer waited\n%s", subtitleLines(log))
		}
		v.reportTrack(play, dutch)
		live, err := a.frontends.broker.CurrentSubtitleSession(ctx, v.access(), play.play)
		if err != nil || live.Options.SubtitleStream != dutch || live.ManualSubtitle {
			t.Errorf("the listing changed the play's choice: %+v (%v)", live, err)
		}
		if after := v.intent(); after != before {
			t.Errorf("the listing changed the stored choice: %+v, then %+v", before, after)
		}
		// German ranks below Dutch: its file is fetched beside the play. Spanish
		// ranks above it, and a stored Spanish file would be the default of the
		// next play. It stays an offer until the viewer picks it.
		v.watch(play, "de")
		if status, _ := subtitles.NewAutomaticBudget(a.db).Status(ctx, viewer.ID, item, "es"); status.Status != "" {
			t.Errorf("Spanish was fetched without being picked: %+v", status)
		}
		next := v.app.play(item, `{"IsPlayback":true}`)
		if _, ok := next.external["de"]; !ok || next.selected != "nl" {
			t.Errorf("the next play selected %q, want Dutch beside the stored German: %+v\n%s", next.selected, next, subtitleLines(log))
		}
		v.wantText(next, "es", "Automatische ondertiteling") // the viewer picks it
		v.report(next, "stopped")

		// The app turns subtitles off for this play: nothing is looked up.
		wantSubtitles(t, a, viewer, "nl", "it")
		searches, _ := stopProvider()
		play = v.app.play(item, `{"IsPlayback":true,"SubtitleStreamIndex":-1}`)
		v.reportTrack(play, -1)
		// Nor does the worker that runs once the play has begun.
		start, err := a.frontends.broker.CurrentSubtitleSession(ctx, v.access(), play.play)
		if err != nil {
			t.Fatal(err)
		}
		a.automaticSubtitleWork(ctx, a.frontends.broker, start)
		if _, ok := play.external["it"]; ok {
			t.Errorf("Italian was listed for a play without subtitles: %+v", play)
		}
		v.report(play, "stopped")
		if after, _ := stopProvider(); after != searches {
			t.Errorf("a play without subtitles searched: %d to %d", searches, after)
		}
	}})
}

// An app that names its track gets its answer at once, however slow the search
// in another language is. The next play lists what that search found, beside
// the named track, and fetches its file.
func TestNamedTrackLeavesTheRestForTheNextPlay(t *testing.T) {
	held := newHeldBack()
	defer held.release()
	// The start worker of the play that is watched holds what it found.
	var parked atomic.Pointer[heldBack]
	log := signalLog{&syncLog{}, []logSignal{{[]string{"startup subtitle early work finished", "outcome=track_ready"}, func() {
		if watched := parked.Load(); watched != nil {
			watched.release()
		}
	}}}}
	automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{log: log, onSearchLanguage: func(ctx context.Context, language string) {
		if language == "de" {
			_ = held.wait(ctx)
		}
	}, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
		v := newSubtitleViewer(ctx, t, a, viewer, item)
		dutch := v.pickDutch()
		named := fmt.Sprintf(`{"IsPlayback":true,"SubtitleStreamIndex":%d}`, dutch)
		wantSubtitles(t, a, viewer, "nl", "de")
		play := v.app.play(item, named)
		if _, ok := play.external["de"]; ok || play.selected != "nl" {
			t.Fatalf("selected %q of %+v, want Dutch alone", play.selected, play)
		}
		if strings.Contains(log.String(), "outcome=timeout") {
			t.Errorf("the answer waited for the German search\n%s", subtitleLines(log.syncLog))
		}
		// The play ends before the search does: only the search's offer is left.
		copy := v.copyOf(play)
		v.report(play, "stopped")
		held.release()
		v.awaitOffers(copy, []string{"nl", "de"}, "de")

		// The stream of the next play starts once its worker holds the offer.
		holds := newHeldBack()
		parked.Store(holds)
		v.app = newUnhurriedClient(ctx, t, a, viewer, func(b unhurriedBroker) frontend.Sessions { return slowStartBroker{b, holds.gone} })
		play = v.app.play(item, named)
		if play.selected != "nl" {
			t.Errorf("the next play selected %q: %+v", play.selected, play)
		}
		v.wantText(play, "de", "Automatische ondertiteling")
		v.watch(play, "de")
		searches, downloads := stopProvider()
		play = v.page.play(item, named)
		if text := v.page.call(http.MethodGet, play.external["de"], ""); play.selected != "nl" || !strings.Contains(text, "Automatische ondertiteling") {
			t.Errorf("the third play selected %q and has %q for German: %+v", play.selected, text, play)
		}
		if s, d := stopProvider(); s != searches || d != downloads {
			t.Errorf("the third play used the provider: searches %d to %d, downloads %d to %d", searches, s, downloads, d)
		}
	}})
}

// The server selects what it attaches in Plex, so a manual choice there still
// stops the start worker. The same play in Jellyfin looks for a subtitle.
func TestManualChoiceStillStopsTheStartInPlex(t *testing.T) {
	for protocol, searched := range map[core.Protocol]bool{"plex": false, "jellyfin": true} {
		t.Run(string(protocol), func(t *testing.T) {
			log, asked := &syncLog{}, make(chan struct{}, 4)
			automaticSubtitleBrokerFlow(t, protocol, automaticSubtitleFixture{log: log, onSearch: func() { asked <- struct{}{} }, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
				b := a.frontends.broker
				access := frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "device"}, Protocol: protocol}
				if err := sessions.NewSubtitleIntents(a.db).Record(ctx, viewer.ID, item, true); err != nil {
					t.Fatal(err)
				}
				caps := core.ClientCaps{ClientID: "device", Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, SubtitleCodecs: []string{"srt", "mov_text"}}
				plan, err := b.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: access.Device, Protocol: protocol, Item: item, Caps: caps, Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}}})
				if err != nil {
					t.Fatal(err)
				}
				play, err := b.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: access.Device, Protocol: protocol, PlanID: plan.ID})
				if err != nil {
					t.Fatal(err)
				}
				path, err := b.StartStream(ctx, access, play.ID, frontend.StreamRequest{Format: frontend.StreamDirect})
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("Range", "bytes=0-1023")
				b.ServeMedia(httptest.NewRecorder(), r)
				if err := b.Report(ctx, access, play.ID, frontend.Timeline{State: "playing", Position: time.Second, Duration: time.Minute}); err != nil {
					t.Fatal(err)
				}
				start, err := b.CurrentSubtitleSession(ctx, access, play.ID)
				if err != nil {
					t.Fatal(err)
				}
				start.OnStartTrack = func(track core.StreamInfo) { t.Errorf("a start track beside a manual choice: %+v", track) }
				a.automaticSubtitleWork(ctx, b, start)
				if searched {
					select {
					case <-asked:
					case <-ctx.Done():
						t.Error("the start did not search")
					}
				} else if n, _ := stopProvider(); n != 0 {
					t.Errorf("%d searches", n)
				}
			}})
		})
	}
}
