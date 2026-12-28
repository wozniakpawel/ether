package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// manualViewer is a viewer's Jellyfin app on the subtitle fixture.
type manualViewer struct {
	mountedClient
	a      *App
	item   core.RatingKey
	access frontend.SessionAccess
}

func newManualViewer(ctx context.Context, t *testing.T, a *App, viewer *core.Viewer, item core.RatingKey) *manualViewer {
	return &manualViewer{mountedClient: newMountedClient(ctx, t, a, viewer, "jellyfin", "Jellyfin Android TV"), a: a, item: item,
		access: frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "device"}, Protocol: "jellyfin"}}
}

func (m *manualViewer) want(languages ...string) {
	m.t.Helper()
	rules := trackprefs.Default()
	rules.SubtitleMode, rules.SubtitleLanguages, rules.AudioLanguages = "always", languages, []string{"en"}
	if err := m.a.trackprefs.PutRules(m.ctx, m.access.Viewer.ID, rules); err != nil {
		m.t.Fatal(err)
	}
}

// shownSource is what the app sees: the default subtitle track and the number
// of each provider language.
type shownSource struct {
	play     string
	selected int
	external map[string]int
}

func (m *manualViewer) read(body string) shownSource {
	m.t.Helper()
	var doc struct {
		PlaySessionId string
		MediaSources  []struct {
			DefaultSubtitleStreamIndex *int
			MediaStreams               []struct {
				Index          int
				Type, Language string
				IsExternal     bool
			}
		}
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil || len(doc.MediaSources) != 1 {
		m.t.Fatalf("sources: %v %s", err, body)
	}
	out := shownSource{play: doc.PlaySessionId, selected: -1, external: map[string]int{}}
	if index := doc.MediaSources[0].DefaultSubtitleStreamIndex; index != nil {
		out.selected = *index
	}
	for _, st := range doc.MediaSources[0].MediaStreams {
		if st.Type == "Subtitle" && st.IsExternal {
			out.external[langtag.Normalize(st.Language)] = st.Index
		}
	}
	return out
}

// open starts a play. named is the subtitle number the app sends, if any.
func (m *manualViewer) open(named ...int) shownSource {
	m.t.Helper()
	body := `{"IsPlayback":true}`
	if len(named) != 0 {
		body = fmt.Sprintf(`{"IsPlayback":true,"SubtitleStreamIndex":%d}`, named[0])
	}
	return m.read(m.call(http.MethodPost, "/Items/"+ids.RatingKeyGUID(m.item)+"/PlaybackInfo", body))
}

func (m *manualViewer) report(play shownSource, index int) {
	m.t.Helper()
	if err := m.a.frontends.broker.Report(m.ctx, m.access, play.play, frontend.Timeline{State: "playing", Position: time.Second, Duration: time.Minute, SubtitleStreamIndex: &index}); err != nil {
		m.t.Fatal(err)
	}
}

// stopStored waits until the title's page lists the language's stored file, then
// stops the play. Stopping drops a fetch that has not begun.
func (m *manualViewer) stopStored(play shownSource, language string) {
	m.t.Helper()
	for {
		page := m.read(m.call(http.MethodGet, "/Items/"+ids.RatingKeyGUID(m.item), ""))
		if _, ok := page.external[language]; ok {
			break
		}
		select {
		case <-m.ctx.Done():
			m.t.Fatalf("the %s subtitle was never stored", language)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := m.a.frontends.broker.Stop(m.ctx, m.access, play.play); err != nil {
		m.t.Fatal(err)
	}
}

func (m *manualViewer) intent() sessions.SubtitleIntent {
	m.t.Helper()
	intent, err := sessions.NewSubtitleIntents(m.a.db).Snapshot(m.ctx, m.access.Viewer.ID, m.item)
	if err != nil {
		m.t.Fatal(err)
	}
	return intent
}

// pickDutch plays the title with one wanted language, turns the subtitle off and
// picks it by hand. It returns the track's number.
func (m *manualViewer) pickDutch() int {
	m.t.Helper()
	m.want("nl")
	play := m.open()
	if index, ok := play.external["nl"]; !ok || index != play.selected {
		m.t.Fatalf("first play selected track %d of %v", play.selected, play.external)
	}
	m.report(play, -1)
	m.report(play, play.selected)
	// While another write holds the database the pick waits in memory.
	for deadline := time.Now().Add(20 * time.Second); !m.intent().Manual; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			m.t.Fatal("the pick was not stored")
		}
	}
	m.stopStored(play, "nl")
	return play.selected
}

// After a pick by hand, the next play's answer lists the wanted languages that
// were missing, also one the viewer ranks above the picked one. The picked track
// stays the default, and nothing is selected or stored for the viewer.
func TestManualPickStillListsMissingLanguages(t *testing.T) {
	automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
		m := newManualViewer(ctx, t, a, viewer, item)
		m.pickDutch()
		before := m.intent()
		m.want("es", "nl", "de")
		play := m.open()
		for _, language := range []string{"es", "de"} {
			if index, ok := play.external[language]; !ok || index == play.selected {
				t.Errorf("%s is not listed beside the picked track: selected %d of %v", language, play.selected, play.external)
			}
		}
		if play.selected != play.external["nl"] {
			t.Errorf("selected track %d of %v, want Dutch", play.selected, play.external)
		}
		m.report(play, play.selected)
		live, err := a.frontends.broker.CurrentSubtitleSession(ctx, m.access, play.play)
		if err != nil || live.Options.SubtitleStream != play.selected || live.ManualSubtitle {
			t.Errorf("the listing changed the play's choice: %+v (%v)", live, err)
		}
		if after := m.intent(); after != before {
			t.Errorf("the listing changed the stored choice: %+v, then %+v", before, after)
		}
		m.stopStored(play, "es")

		// The app turns subtitles off for this play: nothing is looked up.
		m.want("nl", "it")
		play = m.open(-1)
		m.report(play, -1)
		// Nor does the worker that runs once the play has begun.
		start, err := a.frontends.broker.CurrentSubtitleSession(ctx, m.access, play.play)
		if err != nil {
			t.Fatal(err)
		}
		a.automaticSubtitleWork(ctx, a.frontends.broker, start)
		if _, ok := play.external["it"]; ok {
			t.Errorf("Italian was listed for a play without subtitles: %v", play.external)
		}
		if err := a.frontends.broker.Stop(ctx, m.access, play.play); err != nil {
			t.Fatal(err)
		}
		if searches, downloads := stopProvider(); searches != 3 || downloads > 3 {
			t.Errorf("searches=%d downloads=%d, want at most one each for Dutch, Spanish and German", searches, downloads)
		}
	}})
}

// An app that names its track gets its answer at once, however slow the search
// in another language is. What the search finds is stored for the next play.
func TestNamedTrackDoesNotWaitForMissingLanguages(t *testing.T) {
	const limit = 20 * time.Second
	answered := make(chan struct{})
	answer := sync.OnceFunc(func() { close(answered) })
	defer answer()
	automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{answerLimit: limit, onSearchLanguage: func(ctx context.Context, language string) {
		if language == "de" {
			select {
			case <-answered:
			case <-ctx.Done():
			}
		}
	}, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
		m := newManualViewer(ctx, t, a, viewer, item)
		dutch := m.pickDutch()
		m.want("nl", "de")
		started := time.Now()
		play := m.open(dutch)
		if took := time.Since(started); took > limit/2 {
			t.Fatalf("the answer waited %s for the German search", took)
		}
		if _, ok := play.external["de"]; ok || play.selected != dutch {
			t.Fatalf("selected track %d of %v, want Dutch alone", play.selected, play.external)
		}
		answer()
		m.stopStored(play, "de")
		if play = m.open(dutch); play.selected != dutch || play.external["de"] == 0 {
			t.Fatalf("the next play selects track %d of %v, want Dutch beside German", play.selected, play.external)
		}
	}})
}

// The server selects what it attaches in Plex, so a manual choice there still
// stops the start worker. The same play in Jellyfin looks for a subtitle.
func TestManualChoiceStillStopsTheStartInPlex(t *testing.T) {
	for protocol, want := range map[core.Protocol]int32{"plex": 0, "jellyfin": 1} {
		t.Run(string(protocol), func(t *testing.T) {
			automaticSubtitleBrokerFlow(t, protocol, automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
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
				if searches, _ := stopProvider(); searches != want {
					t.Errorf("searches=%d, want %d", searches, want)
				}
			}})
		})
	}
}
