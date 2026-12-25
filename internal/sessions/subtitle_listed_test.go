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
		{name: "manual choice", started: true, mutate: func(s *brokerSession) { s.manualSubtitle = true }},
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
// allows one, nothing is burned in, and the viewer made no choice by hand.
func TestListedSubtitleIsFetchedOnlyWhereTheAppCanUseIt(t *testing.T) {
	external := func(method string) *core.ClientCapabilityProfiles {
		return &core.ClientCapabilityProfiles{Subtitles: []core.ClientSubtitleProfile{{Format: "srt", Method: method}}}
	}
	for _, tc := range []struct {
		name    string
		mutate  func(*brokerSession)
		context func(context.Context) context.Context
		noWait  bool
		fetched bool
	}{
		{name: "fetched", fetched: true},
		{name: "app with text files", mutate: func(s *brokerSession) { s.caps.Profiles = external("External") }, fetched: true},
		{name: "app without text files", mutate: func(s *brokerSession) { s.caps.Profiles = external("Embed") }},
		{name: "delivery without text files", context: func(ctx context.Context) context.Context {
			return frontend.WithStartupSubtitleSelection(ctx, false)
		}},
		{name: "burned in", mutate: func(s *brokerSession) { s.decision.BurnSubtitles = true }},
		{name: "answer never asked", noWait: true},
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
			if got := f.b.StartListedSubtitle(start, listedOffer.ExternalURL); got != tc.fetched || (len(*fetched) == 1) != tc.fetched {
				t.Fatalf("fetch = %t %v, want %t", got, *fetched, tc.fetched)
			}
			if f.b.StartListedSubtitle(start, "ether-subtitle:stored-file") {
				t.Fatal("a stored file was fetched")
			}
			f.b.mu.Lock()
			f.b.sessions["play"].manualSubtitle = true
			f.b.mu.Unlock()
			if f.b.StartListedSubtitle(start, listedOffer.ExternalURL) {
				t.Fatal("fetched beside a choice by hand")
			}
		})
	}
}
