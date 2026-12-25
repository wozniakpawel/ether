package sessions

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

type fencedPlayback struct {
	*fakePlayback
	fenceCalls int
	fenceErr   error
	progress   int
	audio      int // told by SetDirectAudio
}

func (f *fencedPlayback) SetDirectAudio(_ string, stream int) { f.audio = stream }

func (f *fencedPlayback) WithSourceSelection(_ context.Context, id, _ string, fn func(core.MediaInfo) error) error {
	f.fenceCalls++
	if f.fenceErr != nil {
		return f.fenceErr
	}
	ps, ok := f.Session(id)
	if !ok {
		return core.ErrSourceChanged
	}
	return fn(ps.Info)
}

func (f *fencedPlayback) PlaybackProgress(int64, string, core.RatingKey, time.Duration, string) {
	f.progress++
}

func subtitleObservationBroker(t *testing.T, db *sql.DB) (*Broker, *fencedPlayback, frontend.SessionAccess, string) {
	t.Helper()
	fp := &fencedPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}}
	viewer := &core.Viewer{ID: 7}
	dev := core.Device{ID: "shield-tv", Client: "Jellyfin Android TV"}
	key := core.MovieKey(42)

	playID := "play-1"
	fp.sessions[playID] = &core.PlaySession{
		ID:          playID,
		UserID:      viewer.ID,
		ClientID:    clientKey("jellyfin", dev),
		Key:         key,
		Source:      &revisionSource{id: "release-1", name: "release.mkv", size: 1024},
		ViewerState: "playing",
		Info: core.MediaInfo{
			Container: "mkv",
			Duration:  time.Hour,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "hevc"},
				{Index: 1, Type: "audio", Codec: "eac3"},
				{Index: 2, Type: "subtitle", Codec: "subrip"},
				{Index: 3, Type: "audio", Codec: "aac"},
			},
		},
	}

	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	t.Cleanup(events.Close)
	b, err := NewBroker(BrokerDeps{
		DB:            db,
		SurfacePolicy: testSessionPolicy,
		Events:        events,
		Playback:      fp,
		Transcoder:    fakeBrokerTranscoder{},
		Progress:      &fakeProgress{},
		ActiveViewer:  active,
		CanPlay:       func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:  func(*core.Viewer) int { return 0 },
		OnTimeline:    func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: k}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close(context.Background()) })

	sid := "sess-1"
	b.mu.Lock()
	b.sessions[sid] = &brokerSession{
		public:               frontend.Session{ID: sid, ViewerID: viewer.ID, Device: dev, Protocol: "jellyfin", Item: key},
		playID:               playID,
		autoSubtitleIdentity: new(int),
		opts:                 core.DecideOptions{AudioStream: 1, SubtitleStream: -1},
	}
	b.mu.Unlock()

	return b, fp, frontend.SessionAccess{Viewer: viewer, Device: dev, Protocol: "jellyfin"}, sid
}

func TestReportProgressSkipsFenceOnEchoAndToleratesSourceChanged(t *testing.T) {
	ctx := context.Background()
	b, fp, access, sid := subtitleObservationBroker(t, nil)
	audioEcho, subEcho := 1, -1
	if err := b.Report(ctx, access, sid, frontend.Timeline{
		State: "playing", Position: 10 * time.Second, Duration: time.Hour,
		AudioStreamIndex: &audioEcho, SubtitleStreamIndex: &subEcho,
	}); err != nil {
		t.Fatalf("routine echo failed: %v", err)
	}
	if fp.fenceCalls != 0 {
		t.Fatalf("routine echo took selection fence %d times, want 0", fp.fenceCalls)
	}
	if fp.progress != 1 {
		t.Fatalf("routine echo skipped PlaybackProgress (%d)", fp.progress)
	}

	// During failover, WithSourceSelection returns ErrSourceChanged immediately;
	// Report must still succeed and deliver playback telemetry instead of 503ing.
	fp.fenceErr = core.ErrSourceChanged
	subSwitch := 2
	if err := b.Report(ctx, access, sid, frontend.Timeline{
		State: "playing", Position: 15 * time.Second, Duration: time.Hour,
		AudioStreamIndex: &audioEcho, SubtitleStreamIndex: &subSwitch,
	}); err != nil {
		t.Fatalf("progress during failover returned error: %v", err)
	}
	if fp.fenceCalls != 1 || fp.progress != 2 {
		t.Fatalf("failover progress fenceCalls=%d progress=%d, want 1 and 2", fp.fenceCalls, fp.progress)
	}

	// When stable, an invalid track index still fails closed.
	fp.fenceErr = nil
	invalid := 99
	if err := b.Report(ctx, access, sid, frontend.Timeline{
		State: "playing", Position: 20 * time.Second, Duration: time.Hour,
		SubtitleStreamIndex: &invalid,
	}); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("invalid track change = %v, want ErrNotAvailable", err)
	}
}

func TestAudioOnlyChangesLeaveAutomaticSubtitleEligible(t *testing.T) {
	for _, name := range []string{"audio telemetry", "audio telemetry with subtitle echo", "audio command"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			db := store.OpenTest(t)
			b, fp, access, sid := subtitleObservationBroker(t, db)
			audio, off := 3, -1
			if name == "audio command" {
				if err := b.Command(ctx, access.Viewer, sid, frontend.Command{Kind: frontend.CommandSetAudio, StreamIndex: 99}); !errors.Is(err, core.ErrNotAvailable) {
					t.Fatalf("invalid audio command = %v, want ErrNotAvailable", err)
				}
				if err := b.Command(ctx, access.Viewer, sid, frontend.Command{Kind: frontend.CommandSetAudio, StreamIndex: audio}); err != nil {
					t.Fatal(err)
				}
			} else {
				report := frontend.Timeline{State: "playing", AudioStreamIndex: &audio}
				if name == "audio telemetry with subtitle echo" {
					report.SubtitleStreamIndex = &off
				}
				if err := b.Report(ctx, access, sid, report); err != nil {
					t.Fatal(err)
				}
			}

			check := func(wantManual bool) PlayingSubtitleSession {
				t.Helper()
				live, err := b.CurrentSubtitleSession(ctx, access, sid)
				if err != nil {
					t.Fatal(err)
				}
				intent, err := NewSubtitleIntents(db).Snapshot(ctx, access.Viewer.ID, live.Item)
				if err != nil {
					t.Fatal(err)
				}
				if live.ManualSubtitle != wantManual || intent.Manual != wantManual || (intent.Revision != 0) != wantManual {
					t.Fatalf("subtitle veto: session=%t durable=%+v, want manual=%t", live.ManualSubtitle, intent, wantManual)
				}
				return live
			}
			live := check(false)
			if name != "audio command" && (live.Options.AudioStream != audio || live.Options.SubtitleStream != off) {
				t.Fatalf("observed tracks: audio=%d subtitle=%d", live.Options.AudioStream, live.Options.SubtitleStream)
			}
			if name != "audio command" && fp.audio != audio {
				t.Fatalf("playback goes on with track %d when a copy breaks, the app plays %d", fp.audio, audio)
			}

			if name == "audio command" {
				if err := b.Command(ctx, access.Viewer, sid, frontend.Command{Kind: frontend.CommandSetSubtitle, StreamIndex: off}); err != nil {
					t.Fatal(err)
				}
				check(true)
				return
			}

			subtitle := 2
			if err := b.Report(ctx, access, sid, frontend.Timeline{State: "playing", SubtitleStreamIndex: &subtitle}); err != nil {
				t.Fatal(err)
			}
			if got := check(true).Options.SubtitleStream; got != subtitle {
				t.Fatalf("observed subtitle=%d, want %d", got, subtitle)
			}
		})
	}
}

// Jellyfin Web and Jellyfin Desktop report progress without a
// PlaySessionId. The tracks in those reports apply as they do in a session's
// own report: a subtitle change, including to off, vetoes automatic work, and
// an index the source does not have changes nothing.
func TestReportItemProgressObservesTracks(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	b, fp, access, sid := subtitleObservationBroker(t, db)
	b.mu.Lock()
	s := b.sessions[sid]
	s.clientID, s.playbackID, s.format = clientKey(access.Protocol, access.Device), sid, frontend.StreamDirect
	b.owners.BindFor("broker", access.Viewer.ID, s.clientID, s.public.Item, sid, s.playID, true, time.Now())
	b.mu.Unlock()
	key := core.MovieKey(42)
	report := func(audio, subtitle int) {
		t.Helper()
		if err := b.ReportItemProgress(ctx, access, key, frontend.Timeline{
			State: "playing", Position: time.Minute, Duration: time.Hour,
			AudioStreamIndex: &audio, SubtitleStreamIndex: &subtitle, AllowStaleTrackIndices: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	current := func() PlayingSubtitleSession {
		t.Helper()
		live, err := b.CurrentSubtitleSession(ctx, access, sid)
		if err != nil {
			t.Fatal(err)
		}
		return live
	}

	report(1, -1)
	if fp.fenceCalls != 0 {
		t.Fatalf("an echo of the current tracks took the selection fence %d times", fp.fenceCalls)
	}
	if live := current(); live.ManualSubtitle {
		t.Fatal("an echo of the current tracks vetoed automatic subtitles")
	}

	report(3, 2)
	live := current()
	if live.Options.AudioStream != 3 || live.Options.SubtitleStream != 2 || !live.ManualSubtitle {
		t.Fatalf("observed audio=%d subtitle=%d manual=%t, want 3, 2, true", live.Options.AudioStream, live.Options.SubtitleStream, live.ManualSubtitle)
	}
	intent, err := NewSubtitleIntents(db).Snapshot(ctx, access.Viewer.ID, key)
	if err != nil {
		t.Fatal(err)
	}
	if !intent.Manual {
		t.Fatalf("the subtitle choice was not recorded: %+v", intent)
	}

	report(3, -1)
	if got := current().Options.SubtitleStream; got != -1 {
		t.Fatalf("subtitle off was not observed: subtitle=%d", got)
	}

	report(3, 99)
	if got := current().Options.SubtitleStream; got != -1 {
		t.Fatalf("an index the source lacks changed the subtitle to %d", got)
	}
}

// A play that named its track still looks for missing languages. Turning
// subtitles off by hand stops that work, although the play's choice was manual
// from its start.
func TestTurningSubtitlesOffStopsTheLookUpBesideANamedTrack(t *testing.T) {
	ctx := context.Background()
	b, _, access, sid := subtitleObservationBroker(t, nil)
	stopped := make(chan struct{})
	b.mu.Lock()
	b.sessions[sid].manualSubtitle, b.sessions[sid].opts.SubtitleStream = true, 2
	b.sessions[sid].autoSubtitleCancel = sync.OnceFunc(func() { close(stopped) })
	b.mu.Unlock()
	audio, off := 1, -1
	if err := b.Report(ctx, access, sid, frontend.Timeline{State: "playing", Position: 10 * time.Second, Duration: time.Hour, AudioStreamIndex: &audio, SubtitleStreamIndex: &off}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("the look-up went on after subtitles were turned off")
	}
}
