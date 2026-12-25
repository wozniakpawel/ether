package sessions

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// startupSubtitleWorker stands in for the app's automatic subtitle worker:
// a lookup, then (when it finds a track) the publication the app's Attach
// performs, after AwaitPublication when the broker set one.
type startupSubtitleWorker struct {
	deadline time.Time // the last worker's StartDeadline
	searches bool
	searchAt time.Time
	b        *Broker

	// skip models a viewer or title that needs no subtitle (Off, or the
	// preferred language already in the file): the lookup ends with no track.
	skip       bool
	lookupHold chan struct{}
	track      core.StreamInfo // zero publishes startupTrack

	mu                 sync.Mutex
	lookups, published int
	lookupFormats      []frontend.StreamFormat
	publishFormats     []frontend.StreamFormat
	aborted            int
	looked             chan struct{}
	exited             chan struct{}
}

var startupTrack = core.StreamInfo{Index: 7, Type: "subtitle", Language: "nl", Codec: "srt", External: true, ExternalURL: "ether-subtitle:startup-fixture"}

func (w *startupSubtitleWorker) format(id string) frontend.StreamFormat {
	w.b.mu.Lock()
	defer w.b.mu.Unlock()
	if live := w.b.sessions[id]; live != nil {
		return live.format
	}
	return ""
}

func (w *startupSubtitleWorker) run(ctx context.Context, _ *Broker, start PlayingSubtitleSession) {
	w.mu.Lock()
	w.deadline = start.StartDeadline
	w.mu.Unlock()
	defer func() {
		select {
		case w.exited <- struct{}{}:
		default:
		}
	}()
	w.mu.Lock()
	w.lookups++
	w.lookupFormats = append(w.lookupFormats, w.format(start.ID))
	w.mu.Unlock()
	select {
	case w.looked <- struct{}{}:
	default:
	}
	if w.searches {
		time.Sleep(time.Until(w.searchAt))
		start.OnStartSearch(time.Now())
	}
	if w.lookupHold != nil {
		select {
		case <-w.lookupHold:
		case <-ctx.Done():
			return
		}
	}
	if w.skip || start.OnStartTrack == nil {
		return
	}
	if start.AwaitPublication != nil {
		if err := start.AwaitPublication(ctx); err != nil {
			w.mu.Lock()
			w.aborted++
			w.mu.Unlock()
			return
		}
	}
	// The app's Attach revalidates the session here, as it always has.
	if _, err := w.b.RevalidateSubtitleSession(ctx, start); err != nil {
		return
	}
	w.mu.Lock()
	w.published++
	w.publishFormats = append(w.publishFormats, w.format(start.ID))
	w.mu.Unlock()
	track := startupTrack
	if w.track.Type != "" {
		track = w.track
	}
	start.OnStartTrack(track)
}

func (w *startupSubtitleWorker) counts() (lookups, published, aborted int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lookups, w.published, w.aborted
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

type startupFixture struct {
	b      *Broker
	worker *startupSubtitleWorker
	access frontend.SessionAccess
	logs   *syncBuffer
}

func newStartupFixture(t *testing.T, worker *startupSubtitleWorker, wait time.Duration) *startupFixture {
	t.Helper()
	fp := &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 64}
	viewer := &core.Viewer{ID: 7}
	dev := core.Device{ID: "startup-device", Client: "Jellyfin Android TV"}
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	t.Cleanup(events.Close)
	logs := &syncBuffer{}
	b, err := NewBroker(BrokerDeps{
		SurfacePolicy:       testSessionPolicy,
		Events:              events,
		Playback:            fp,
		Transcoder:          fakeBrokerTranscoder{},
		Progress:            &fakeProgress{},
		ActiveViewer:        active,
		CanPlay:             func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:        func(*core.Viewer) int { return 0 },
		OnTimeline:          func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		OnActualPlaying:     worker.run,
		StartupSubtitleWait: wait,
		Logger:              slog.New(slog.NewTextHandler(logs, nil)),
		OpenSubtitle: func(string, string) (io.ReadCloser, string, error) {
			return nil, "", core.ErrNotAvailable
		},
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: k}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	worker.b = b
	if worker.looked == nil {
		worker.looked = make(chan struct{}, 64)
	}
	if worker.exited == nil {
		worker.exited = make(chan struct{}, 64)
	}
	t.Cleanup(func() { b.Close(context.Background()) })
	return &startupFixture{b: b, worker: worker, access: frontend.SessionAccess{Viewer: viewer, Device: dev, Protocol: "jellyfin"}, logs: logs}
}

// open adds an opened session whose stream has not started (no format), as
// Open leaves it.
func (f *startupFixture) open(t *testing.T, sid string, mutate func(*brokerSession)) string {
	t.Helper()
	fp := f.b.deps.Playback.(*fakePlayback)
	playID := "play-" + sid
	key := core.MovieKey(42)
	fp.mu.Lock()
	fp.sessions[playID] = &core.PlaySession{
		ID: playID, UserID: f.access.Viewer.ID, ClientID: clientKey("jellyfin", f.access.Device), Key: key,
		Source: &revisionSource{id: "release-" + sid, name: "release.mkv", size: 1024},
		Info: core.MediaInfo{Container: "mkv", Duration: time.Hour, Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264"},
			{Index: 1, Type: "audio", Codec: "aac", Language: "en"},
		}},
	}
	ps := fp.sessions[playID]
	fp.mu.Unlock()
	s := &brokerSession{
		public:               frontend.Session{ID: sid, ViewerID: f.access.Viewer.ID, Device: f.access.Device, Protocol: "jellyfin", Item: key},
		playID:               playID,
		autoSubtitleIdentity: new(int),
		opts:                 core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: 1, SubtitleStream: -1},
		decision:             core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, AudioCopy: true},
	}
	if mutate != nil {
		mutate(s)
	}
	f.b.mu.Lock()
	f.b.sessions[sid] = s
	f.b.mu.Unlock()
	return core.SourceRevision(ps)
}

// startStream is what StartStream leaves behind that the wait point reads.
func (f *startupFixture) startStream(sid string) {
	f.b.mu.Lock()
	if live := f.b.sessions[sid]; live != nil {
		live.format = frontend.StreamHLS
	}
	f.b.mu.Unlock()
}

type startupOutcome struct {
	track      core.StreamInfo
	ok         bool
	opts       core.DecideOptions
	startupID  string
	startEpoch uint64
}

func (f *startupFixture) outcome(sid string, track core.StreamInfo, ok bool) startupOutcome {
	f.b.mu.Lock()
	defer f.b.mu.Unlock()
	live := f.b.sessions[sid]
	return startupOutcome{track: track, ok: ok, opts: live.opts, startupID: live.startupSubtitleID, startEpoch: live.subtitleStartEpoch}
}

func (f *startupFixture) waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		f.b.mu.Lock()
		busy := f.b.autoSubtitleRunning != 0
		for _, s := range f.b.sessions {
			busy = busy || s.autoSubtitleQueued
		}
		f.b.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("subtitle worker did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal(what)
	}
}

// Today's order: StartStream, then the startup worker, then the wait.
func lateStartupOutcome(t *testing.T, mutate func(*brokerSession), skip bool) startupOutcome {
	t.Helper()
	f := newStartupFixture(t, &startupSubtitleWorker{skip: skip}, 5*time.Second)
	revision := f.open(t, "late", mutate)
	f.startStream("late")
	track, ok := f.b.PreferredSubtitleAtStart(context.Background(), f.access, "late", revision)
	f.waitIdle(t)
	return f.outcome("late", track, ok)
}

func TestStartupSubtitleEarlyStartRunsBeforeStreamStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newStartupFixture(t, &startupSubtitleWorker{}, 5*time.Second)
	revision := f.open(t, "early", nil)
	if !f.b.StartPreferredSubtitle(ctx, f.access, "early", revision, time.Now()) {
		t.Fatal("early start refused")
	}
	waitSignal(t, f.worker.looked, "the early lookup did not run before the stream started")
	// A found track waits for the stream start; nothing is published yet.
	time.Sleep(20 * time.Millisecond)
	if _, published, _ := f.worker.counts(); published != 0 {
		t.Fatal("early worker published before StartStream")
	}
	// The real StartStream runs while the early worker holds its track.
	if _, err := f.b.StartStream(ctx, f.access, "early", frontend.StreamRequest{Format: frontend.StreamDirect}); err != nil {
		t.Fatal(err)
	}
	if _, published, _ := f.worker.counts(); published != 0 {
		t.Fatal("early worker published during StartStream")
	}
	track, ok := f.b.PreferredSubtitleAtStart(ctx, f.access, "early", revision)
	if !ok || track.Index != startupTrack.Index || !track.Default || track.ExternalURL != "" {
		t.Fatalf("wait point = %+v, %t", track, ok)
	}
	f.waitIdle(t)
	f.worker.mu.Lock()
	lookupFormats, publishFormats := f.worker.lookupFormats, f.worker.publishFormats
	f.worker.mu.Unlock()
	if len(lookupFormats) != 1 || lookupFormats[0] != "" {
		t.Fatalf("lookup ran with formats %v, want before StartStream", lookupFormats)
	}
	if len(publishFormats) != 1 || publishFormats[0] != frontend.StreamDirect {
		t.Fatalf("publication saw formats %v, want after StartStream", publishFormats)
	}
	logs := f.logs.String()
	for _, want := range []string{"startup subtitle early start", "since_request_ms=", "startup subtitle early work finished", "outcome=track_ready", "startup subtitle wait", "wait_ms=", "early=true"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("timing logs lack %q:\n%s", want, logs)
		}
	}
}

func TestStartupSubtitleWaitPointMatchesLateStart(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*brokerSession)
		skip   bool
	}{
		{name: "sidecar default"},
		// Burn-in comes from the session's decision: the track is offered but
		// does not replace the burned subtitle, exactly as before.
		{name: "burned subtitle kept", mutate: func(s *brokerSession) { s.decision.BurnSubtitles = true }},
		{name: "no track needed", skip: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := lateStartupOutcome(t, tc.mutate, tc.skip)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := newStartupFixture(t, &startupSubtitleWorker{skip: tc.skip}, 5*time.Second)
			revision := f.open(t, "late", tc.mutate)
			if !f.b.StartPreferredSubtitle(ctx, f.access, "late", revision, time.Now()) {
				t.Fatal("early start refused")
			}
			waitSignal(t, f.worker.looked, "early lookup")
			f.startStream("late")
			track, ok := f.b.PreferredSubtitleAtStart(ctx, f.access, "late", revision)
			f.waitIdle(t)
			got := f.outcome("late", track, ok)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("early start = %+v\nlate start = %+v", got, want)
			}
			if lookups, _, _ := f.worker.counts(); lookups != 1 {
				t.Fatalf("lookups = %d, want 1", lookups)
			}
		})
	}
}

func TestStartupSubtitleWaitReturnsAtOnceWhenEarlyWorkDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f := newStartupFixture(t, &startupSubtitleWorker{skip: true}, 5*time.Second)
		revision := f.open(t, "done", nil)
		if !f.b.StartPreferredSubtitle(ctx, f.access, "done", revision, time.Now()) {
			t.Fatal("early start refused")
		}
		waitSignal(t, f.worker.exited, "early worker did not finish")
		f.waitIdle(t)
		f.startStream("done")
		started := time.Now()
		if _, ok := f.b.PreferredSubtitleAtStart(ctx, f.access, "done", revision); ok {
			t.Fatal("track offered for a viewer that needs none")
		}
		if waited := time.Since(started); waited > time.Second {
			t.Fatalf("wait point waited %s after the early work finished", waited)
		}
		if lookups, _, _ := f.worker.counts(); lookups != 1 {
			t.Fatalf("lookups = %d, want 1 (no second worker)", lookups)
		}
		if logs := f.logs.String(); !strings.Contains(logs, "outcome=no_track") || !strings.Contains(logs, "early=true outcome=none") {
			t.Fatalf("logs:\n%s", logs)
		}
	})
}

func TestStartupSubtitleEarlyStartKeepsTheWaitBudget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hold := make(chan struct{})
	f := newStartupFixture(t, &startupSubtitleWorker{lookupHold: hold}, 50*time.Millisecond)
	revision := f.open(t, "slow", nil)
	if !f.b.StartPreferredSubtitle(ctx, f.access, "slow", revision, time.Now()) {
		t.Fatal("early start refused")
	}
	f.startStream("slow")
	if _, ok := f.b.PreferredSubtitleAtStart(ctx, f.access, "slow", revision); ok {
		t.Fatal("slow lookup answered within the budget")
	}
	// As before, the worker outlives the response and still publishes.
	close(hold)
	f.waitIdle(t)
	if _, published, aborted := f.worker.counts(); published != 1 || aborted != 0 {
		t.Fatalf("published=%d aborted=%d, want the late track published", published, aborted)
	}
	if !strings.Contains(f.logs.String(), "outcome=timeout") {
		t.Fatalf("logs:\n%s", f.logs.String())
	}
}

// An offer found after the play answer left is fetched for the next play, but
// only where the answer would have selected and fetched it.
func TestStartupSubtitleFoundLateIsFetched(t *testing.T) {
	offer := startupTrack
	offer.ExternalURL, offer.Default = core.PreparedSubtitleURLPrefix+"late", true
	listed := offer
	listed.Default = false
	for _, tc := range []struct {
		name    string
		track   core.StreamInfo
		mutate  func(*brokerSession)
		after   func(*brokerSession)
		expired bool
		list    bool
		want    int
	}{
		{name: "after the wait", track: offer, want: 1},
		{name: "deadline already over", track: offer, expired: true, want: 1},
		{name: "automatic downloads off", track: listed},
		{name: "already a file", track: startupTrack},
		{name: "adapter does not select", track: offer, list: true},
		{name: "app without external text", track: offer, mutate: func(s *brokerSession) {
			s.caps.Profiles = &core.ClientCapabilityProfiles{Subtitles: []core.ClientSubtitleProfile{{Format: "srt", Method: "Encode"}}}
		}},
		{name: "chosen by hand meanwhile", track: offer, after: func(s *brokerSession) { s.manualSubtitle = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hold := make(chan struct{})
			f := newStartupFixture(t, &startupSubtitleWorker{lookupHold: hold, track: tc.track}, 50*time.Millisecond)
			var fetched atomic.Int32
			f.b.deps.StartPreparedSubtitle = func(playID, _, id string) {
				if playID != "play-late" || id != offer.ExternalURL {
					t.Errorf("fetched %q for %q", id, playID)
				}
				fetched.Add(1)
			}
			revision := f.open(t, "late", tc.mutate)
			if !f.b.StartPreferredSubtitle(t.Context(), f.access, "late", revision, time.Now()) {
				t.Fatal("early start refused")
			}
			f.startStream("late")
			ctx := t.Context()
			if tc.expired {
				past := time.Now().Add(-time.Minute)
				ctx = frontend.WithStartupTrackDeadline(ctx, past, past)
			}
			if tc.list {
				ctx = frontend.WithStartupSubtitleSelection(ctx, false)
			}
			if _, ok := f.b.PreferredSubtitleAtStart(ctx, f.access, "late", revision); ok {
				t.Fatal("answered before the search")
			}
			if tc.after != nil {
				f.b.mu.Lock()
				tc.after(f.b.sessions["late"])
				f.b.mu.Unlock()
			}
			close(hold)
			f.waitIdle(t)
			if got := int(fetched.Load()); got != tc.want {
				t.Fatalf("fetched %d times, want %d", got, tc.want)
			}
		})
	}
}

func TestStartupSubtitleOffViewerNotStartedEarly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// An explicit subtitle choice (including Off) is manual: no worker ran
	// before, and none runs early.
	want := lateStartupOutcome(t, func(s *brokerSession) { s.manualSubtitle = true }, false)
	f := newStartupFixture(t, &startupSubtitleWorker{}, 5*time.Second)
	revision := f.open(t, "off", func(s *brokerSession) { s.manualSubtitle = true })
	if f.b.StartPreferredSubtitle(ctx, f.access, "off", revision, time.Now()) {
		t.Fatal("early start ran for a manual subtitle choice")
	}
	f.startStream("off")
	track, ok := f.b.PreferredSubtitleAtStart(ctx, f.access, "off", revision)
	if got := f.outcome("off", track, ok); !reflect.DeepEqual(got, want) || ok {
		t.Fatalf("off viewer = %+v, want %+v", got, want)
	}
	if lookups, _, _ := f.worker.counts(); lookups != 0 {
		t.Fatalf("lookups = %d, want 0", lookups)
	}
}

func TestStartupSubtitleEarlyWorkAbandonedWithoutWaitPoint(t *testing.T) {
	for _, name := range []string{"request ended", "session stopped", "playing report"} {
		t.Run(name, func(t *testing.T) {
			request, endRequest := context.WithCancel(context.Background())
			defer endRequest()
			f := newStartupFixture(t, &startupSubtitleWorker{}, 5*time.Second)
			revision := f.open(t, "orphan", nil)
			if !f.b.StartPreferredSubtitle(request, f.access, "orphan", revision, time.Now()) {
				t.Fatal("early start refused")
			}
			waitSignal(t, f.worker.looked, "early lookup")
			switch name {
			case "request ended":
				endRequest()
			case "session stopped":
				// A failed StartStream stops the session.
				if err := f.b.Stop(context.Background(), f.access, "orphan"); err != nil {
					t.Fatal(err)
				}
			case "playing report":
				f.b.mu.Lock()
				s := *f.b.sessions["orphan"]
				f.b.mu.Unlock()
				f.b.abandonEarlyStartup(s.public.ID)
			}
			waitSignal(t, f.worker.exited, "abandoned worker did not exit")
			f.waitIdle(t)
			if _, published, aborted := f.worker.counts(); published != 0 || aborted != 1 {
				t.Fatalf("published=%d aborted=%d, want an abandoned worker to publish nothing", published, aborted)
			}
			f.b.mu.Lock()
			live := f.b.sessions["orphan"]
			var pending *earlyStartupSubtitle
			var epoch uint64
			var queued bool
			if live != nil {
				pending, epoch, queued = live.startupEarly, live.subtitleStartEpoch, live.autoSubtitleQueued
			}
			f.b.mu.Unlock()
			if name == "session stopped" || (pending != nil && pending.state.Load() == earlyStartupAborted) {
				pending = nil
			}
			if pending != nil || epoch != 0 || queued {
				t.Fatalf("abandoned early start left state: pending=%v epoch=%d queued=%t", pending != nil, epoch, queued)
			}
		})
	}
}

func TestStartupSubtitleSourceChangeFallsBackToLateStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newStartupFixture(t, &startupSubtitleWorker{}, 5*time.Second)
	revision := f.open(t, "changed", nil)
	if !f.b.StartPreferredSubtitle(ctx, f.access, "changed", revision, time.Now()) {
		t.Fatal("early start refused")
	}
	waitSignal(t, f.worker.looked, "early lookup")
	// The session's subtitle identity changed after Open (a source recovery).
	f.b.mu.Lock()
	f.b.sessions["changed"].autoSubtitleIdentity = new(int)
	f.b.mu.Unlock()
	f.startStream("changed")
	track, ok := f.b.PreferredSubtitleAtStart(ctx, f.access, "changed", revision)
	f.waitIdle(t)
	if !ok || track.Index != startupTrack.Index {
		t.Fatalf("fallback wait point = %+v, %t", track, ok)
	}
	if lookups, published, aborted := f.worker.counts(); lookups != 2 || published != 1 || aborted != 1 {
		t.Fatalf("lookups=%d published=%d aborted=%d, want the stale early worker dropped and a fresh one used", lookups, published, aborted)
	}
}

// Run with -race: the wait point, the request ending and a playing report
// race each other; the answer and publication stay consistent.
func TestStartupSubtitleEarlyStartRace(t *testing.T) {
	f := newStartupFixture(t, &startupSubtitleWorker{}, 5*time.Second)
	for i := range 40 {
		sid := fmt.Sprintf("race-%d", i)
		revision := f.open(t, sid, nil)
		request, endRequest := context.WithCancel(context.Background())
		if !f.b.StartPreferredSubtitle(request, f.access, sid, revision, time.Now()) {
			endRequest()
			t.Fatal("early start refused")
		}
		f.startStream(sid)
		var wg sync.WaitGroup
		var got atomic.Bool
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, ok := f.b.PreferredSubtitleAtStart(context.Background(), f.access, sid, revision)
			got.Store(ok)
		}()
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				endRequest()
			}
		}()
		go func() {
			defer wg.Done()
			if i%3 == 0 {
				f.b.abandonEarlyStartup(sid)
			}
		}()
		wg.Wait()
		endRequest()
		f.waitIdle(t)
		if !got.Load() {
			t.Fatalf("iteration %d: wait point lost the track", i)
		}
		f.b.mu.Lock()
		live := f.b.sessions[sid]
		startup := live.startupSubtitle
		pending := live.startupEarly
		f.b.mu.Unlock()
		if startup == nil || startup.track.Index != startupTrack.Index || pending != nil {
			t.Fatalf("iteration %d: startup=%+v pending=%v", i, startup, pending != nil)
		}
	}
	lookups, published, aborted := f.worker.counts()
	if published != 40 || lookups != published+aborted {
		t.Fatalf("lookups=%d published=%d aborted=%d", lookups, published, aborted)
	}
}

// Early workers parked at their gate do no I/O and leave the two worker
// slots to other sessions, as before early starts existed.
func TestStartupSubtitleParkedEarlyWorkersLeaveSlotsFree(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newStartupFixture(t, &startupSubtitleWorker{}, 5*time.Second)
	revisions := map[string]string{}
	for _, sid := range []string{"parked-1", "parked-2"} {
		revisions[sid] = f.open(t, sid, nil)
		if !f.b.StartPreferredSubtitle(ctx, f.access, sid, revisions[sid], time.Now()) {
			t.Fatal("early start refused", sid)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		f.b.mu.Lock()
		running := f.b.autoSubtitleRunning
		f.b.mu.Unlock()
		if lookups, _, _ := f.worker.counts(); lookups == 2 && running == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("early workers did not park")
		}
		time.Sleep(time.Millisecond)
	}
	revision := f.open(t, "third", nil)
	f.startStream("third")
	if track, ok := f.b.PreferredSubtitleAtStart(ctx, f.access, "third", revision); !ok || track.Index != startupTrack.Index {
		t.Fatalf("third session = %+v, %t, want a worker slot", track, ok)
	}
	for sid, revision := range revisions {
		f.startStream(sid)
		if _, ok := f.b.PreferredSubtitleAtStart(ctx, f.access, sid, revision); !ok {
			t.Fatal("parked worker lost its track", sid)
		}
	}
	f.waitIdle(t)
	if _, published, aborted := f.worker.counts(); published != 3 || aborted != 0 {
		t.Fatalf("published=%d aborted=%d", published, aborted)
	}
}

// A worker that starts only at the wait point learns when the answer leaves, so
// it does not hold a found track past it.
func TestLateStartupWorkerKnowsTheAnswerDeadline(t *testing.T) {
	f := newStartupFixture(t, &startupSubtitleWorker{}, 0)
	revision := f.open(t, "late", nil)
	f.startStream("late")
	requested := time.Now()
	ctx := frontend.WithStartupTrackDeadline(t.Context(), requested, requested)
	if _, ok := f.b.PreferredSubtitleAtStart(ctx, f.access, "late", revision); !ok {
		t.Fatal("no track")
	}
	f.waitIdle(t)
	f.worker.mu.Lock()
	defer f.worker.mu.Unlock()
	if want := frontend.StartupTrackDeadline(requested, requested); !f.worker.deadline.Equal(want) {
		t.Fatalf("the worker's deadline is %v, want %v", f.worker.deadline, want)
	}
}

// An app that named its track gets its answer without waiting for a search. A
// track the early worker already holds is listed, never selected. An app that
// turned subtitles off starts nothing.
func TestStartListsBesideANamedTrack(t *testing.T) {
	for _, tc := range []struct {
		name         string
		named        int
		early, found bool
		started      bool
		listed       int
	}{
		{"found before the answer", 2, true, true, true, 1},
		{"search still running", 2, true, false, true, 0},
		{"worker started at the answer", 2, false, false, true, 0},
		{"off", -1, true, true, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStartupFixture(t, &startupSubtitleWorker{}, 5*time.Second)
			revision := f.open(t, "named", func(s *brokerSession) { s.manualSubtitle, s.opts.SubtitleStream = true, tc.named })
			fp := f.b.deps.Playback.(*fakePlayback)
			running, found := make(chan struct{}, 4), make(chan struct{})
			f.b.deps.OnActualPlaying = func(ctx context.Context, _ *Broker, start PlayingSubtitleSession) {
				running <- struct{}{}
				select {
				case <-found:
				case <-ctx.Done():
					return
				}
				if start.AwaitPublication != nil && start.AwaitPublication(ctx) != nil {
					return
				}
				fp.mu.Lock()
				defer fp.mu.Unlock()
				ps := *fp.sessions["play-named"]
				ps.Info.Streams = append(slices.Clone(ps.Info.Streams), startupTrack)
				fp.sessions["play-named"] = &ps
			}
			if tc.found {
				close(found)
			}
			if tc.early {
				if got := f.b.StartPreferredSubtitle(t.Context(), f.access, "named", revision, time.Now()); got != tc.started {
					t.Fatalf("early start = %t, want %t", got, tc.started)
				}
			}
			for tc.early && tc.started && tc.found {
				f.b.mu.Lock()
				ready := f.b.sessions["named"].startupEarly.ready.Load()
				f.b.mu.Unlock()
				if ready {
					break
				}
				time.Sleep(time.Millisecond)
			}
			f.startStream("named")
			began := time.Now()
			track, ok := f.b.PreferredSubtitleAtStart(t.Context(), f.access, "named", revision)
			if took := time.Since(began); (!tc.found && took >= namedTrackGrace) || took > 2*time.Second {
				t.Errorf("the answer waited %s", took)
			}
			offers := f.b.OfferedSubtitlesAtStart(t.Context(), f.access, "named", revision)
			if out := f.outcome("named", track, ok); out.ok || out.opts.SubtitleStream != tc.named {
				t.Errorf("the start replaced the named track: %+v", out)
			}
			if len(offers) != tc.listed || (len(offers) == 1 && offers[0].Default) {
				t.Errorf("listed %+v, want %d", offers, tc.listed)
			}
			if tc.started {
				waitSignal(t, running, "no search was started")
			} else if len(running) != 0 {
				t.Error("a search was started")
			}
			if !tc.found {
				close(found)
			}
			f.waitIdle(t)
		})
	}
}
