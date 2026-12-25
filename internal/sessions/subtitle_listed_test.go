package sessions

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

var listedOffer = core.StreamInfo{Index: 8, Type: "subtitle", Language: "de", Codec: "srt", External: true, ExternalURL: core.PreparedSubtitleURLPrefix + "listed-fixture"}

// listedFixture is a play whose source has an offer in a second language.
func listedFixture(t *testing.T, mutate func(*brokerSession)) (*startupFixture, string, *[]string) {
	t.Helper()
	f := newStartupFixture(t, &startupSubtitleWorker{skip: true}, 0)
	revision := f.open(t, "play", mutate)
	fp := f.b.deps.Playback.(*fakePlayback)
	fp.mu.Lock()
	ps := *fp.sessions["play-play"]
	ps.Info.Streams = append(slices.Clone(ps.Info.Streams), listedOffer)
	fp.sessions["play-play"] = &ps
	fp.mu.Unlock()
	fetched := &[]string{}
	f.b.deps.StartPreparedSubtitle = func(_, _, id string) { *fetched = append(*fetched, id) }
	return f, revision, fetched
}

// The answer lists the offers on the source under the checks of the first
// language's track, and never as the default.
func TestOfferedSubtitlesAtStartFollowsTheStartupChecks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*brokerSession)
		access  func(*frontend.SessionAccess)
		started bool
		deps    func(*Broker)
		listed  int
	}{
		{name: "listed", started: true, listed: 1},
		{name: "no device", started: true, access: func(a *frontend.SessionAccess) { a.Device.ID = "" }},
		{name: "no subtitle reader", started: true, deps: func(b *Broker) { b.deps.OpenSubtitle = nil }},
		{name: "stream not started"},
		{name: "another viewer", started: true, access: func(a *frontend.SessionAccess) { a.Viewer = &core.Viewer{ID: 8} }},
		{name: "named track", started: true, mutate: func(s *brokerSession) { s.manualSubtitle, s.opts.SubtitleStream = true, 2 }, listed: 1},
		{name: "subtitles turned off", started: true, mutate: func(s *brokerSession) { s.manualSubtitle = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, revision, _ := listedFixture(t, tc.mutate)
			if tc.started {
				f.startStream("play")
			}
			if tc.deps != nil {
				tc.deps(f.b)
			}
			access := f.access
			if tc.access != nil {
				tc.access(&access)
			}
			offers := f.b.OfferedSubtitlesAtStart(context.Background(), access, "play", revision)
			if len(offers) != tc.listed {
				t.Fatalf("listed %+v, want %d", offers, tc.listed)
			}
			if len(offers) == 1 && (offers[0].Default || offers[0].ExternalURL != "" || offers[0].Index != listedOffer.Index) {
				t.Fatalf("offer %+v", offers[0])
			}
			if other := f.b.OfferedSubtitlesAtStart(context.Background(), f.access, "play", revision+"x"); len(other) != 0 {
				t.Fatalf("listed for another revision: %+v", other)
			}
		})
	}
}

// The file of a listed offer is fetched only where the first language's track
// would have been: the app takes a text file beside the video, the delivery
// allows one, and nothing is burned in. Beside a choice the viewer made by hand
// it is fetched while a subtitle is on, and not once subtitles are turned off.
func TestListedSubtitleIsFetchedOnlyWhereTheAppCanUseIt(t *testing.T) {
	external := func(method string) *core.ClientCapabilityProfiles {
		return &core.ClientCapabilityProfiles{Subtitles: []core.ClientSubtitleProfile{{Format: "srt", Method: method}}}
	}
	for _, tc := range []struct {
		name    string
		mutate  func(*brokerSession)
		context func(context.Context) context.Context
		noWait  bool
		manual  bool // the viewer's stored choice was made by hand
		fetched bool
		usable  bool // the app could use the file, were a subtitle on
	}{
		{name: "fetched", fetched: true},
		{name: "app with text files", mutate: func(s *brokerSession) { s.caps.Profiles = external("External") }, fetched: true},
		{name: "app without text files", mutate: func(s *brokerSession) { s.caps.Profiles = external("Embed") }},
		{name: "delivery without text files", context: func(ctx context.Context) context.Context {
			return frontend.WithStartupSubtitleSelection(ctx, false)
		}},
		{name: "burned in", mutate: func(s *brokerSession) { s.decision.BurnSubtitles = true }},
		{name: "answer never asked", noWait: true},
		{name: "beside a stored choice by hand", manual: true, mutate: func(s *brokerSession) { s.opts.SubtitleStream = 2 }, fetched: true},
		{name: "subtitles off after a choice by hand", manual: true, usable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, revision, fetched := listedFixture(t, tc.mutate)
			f.startStream("play")
			ctx := context.Background()
			if tc.context != nil {
				ctx = tc.context(ctx)
			}
			if !tc.noWait {
				f.b.PreferredSubtitleAtStart(ctx, f.access, "play", revision)
				f.waitIdle(t)
			}
			start := PlayingSubtitleSession{Access: f.access, ID: "play", SourceID: "play-play", SourceRevision: revision}
			if got := f.b.StartListedSubtitle(start, listedOffer.ExternalURL, tc.manual); got != tc.fetched || (len(*fetched) == 1) != tc.fetched {
				t.Fatalf("fetch = %t %v, want %t", got, *fetched, tc.fetched)
			}
			if f.b.StartListedSubtitle(start, "ether-subtitle:stored-file", tc.manual) {
				t.Fatal("a stored file was fetched")
			}
			// The play named its track: fetched while that track is on, and no
			// more once the viewer has turned subtitles off.
			for _, named := range []int{2, -1} {
				f.b.mu.Lock()
				f.b.sessions["play"].manualSubtitle, f.b.sessions["play"].opts.SubtitleStream = true, named
				f.b.mu.Unlock()
				if got := f.b.StartListedSubtitle(start, listedOffer.ExternalURL, false); got != ((tc.fetched || tc.usable) && named >= 0) {
					t.Fatalf("beside named track %d: fetch = %t", named, got)
				}
			}
		})
	}
}
