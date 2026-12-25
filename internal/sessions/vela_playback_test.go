package sessions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVelaPlaybackClusterReadsOnlyCurrentScopedBindings(t *testing.T) {
	db := store.OpenTest(t)
	hub := clusterbus.NewHub()
	local := clusterStore{db: db, node: "local", policy: testSessionPolicy}
	peer := clusterStore{db: db, node: "peer", policy: testSessionPolicy}
	dead := clusterStore{db: db, node: "dead", policy: testSessionPolicy}
	ctx, now := t.Context(), time.Now()
	b := &Broker{deps: BrokerDeps{Now: func() time.Time { return now }}, cluster: &brokerCluster{store: local, node: hub.Node("local")}}
	hub.Node("peer")
	put := func(c clusterStore, id, protocol string, viewer int64, device string, stamp time.Time, queued bool) {
		t.Helper()
		s := frontend.Session{ID: id, Protocol: frontend.Protocol(protocol), ViewerID: viewer, Item: core.MovieKey(1), Device: core.Device{ID: device, Client: "secret"}, StartedAt: stamp}
		if err := c.putPlayback(ctx, s, id+"-source", core.Viewer{ID: viewer}, stamp, queued); err != nil {
			t.Fatal(err)
		}
	}
	put(local, "superseded", "vela", 7, "tv", now, false)
	put(peer, "current", "vela", 7, "tv", now, false)
	put(peer, "queued", "vela", 7, "tv", now, true)
	put(local, "own", "vela", 1, "tablet", now, false)
	put(local, "stale", "vela", 9, "tv", now.Add(-100*time.Second), false)
	put(dead, "dead", "vela", 9, "tablet", now, false)
	put(peer, "jellyfin", "jellyfin", 7, "tv", now, false)
	for _, tc := range []struct {
		viewer *frontend.Viewer
		want   map[string]string
	}{
		{&core.Viewer{ID: 7}, map[string]string{"current": "tv"}},
		{&core.Viewer{ID: 8}, nil},
		{&core.Viewer{ID: 1, IsOwner: true, Delegated: true}, map[string]string{"own": "tablet"}},
		{&core.Viewer{ID: 1, IsOwner: true}, map[string]string{"current": "tv", "own": "tablet"}},
	} {
		rows, err := b.VelaPlaybackBindings(ctx, tc.viewer)
		if err != nil || len(rows) != len(tc.want) {
			t.Fatalf("viewer %+v, rows %+v, err %v; want %v", tc.viewer, rows, err, tc.want)
		}
		for _, row := range rows {
			if row.SourceID != row.SessionID+"-source" || row.DeviceID != tc.want[row.SessionID] {
				t.Fatalf("unexpected binding: %+v", row)
			}
		}
	}
}

func TestVelaPlaybackScopedEventsAcrossNodes(t *testing.T) {
	hub := clusterbus.NewHub()
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		return &core.Viewer{ID: id, IsOwner: id == 1}, nil
	}
	origin := NewEventBus(hub.Node("source"), active)
	peer := NewEventBus(hub.Node("reader"), active)
	t.Cleanup(origin.Close)
	t.Cleanup(peer.Close)
	ctx := t.Context()
	subscribe := func(bus *EventBus, id int64, owner bool) <-chan frontend.Event {
		t.Helper()
		ch, err := BindEvents(bus, "plex").Subscribe(ctx, frontend.EventScope{Viewer: &core.Viewer{ID: id}, Owner: owner, VelaPlaybackOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		return ch
	}
	local, remote, friend, other := subscribe(origin, 1, true), subscribe(peer, 1, true), subscribe(peer, 7, false), subscribe(peer, 8, false)
	s := &brokerSession{public: frontend.Session{ID: "public", ViewerID: 7, Protocol: "vela", Channel: "news", MediaPath: "/grant", Device: core.Device{ID: "tv", Client: "secret"}}, playID: "tune"}
	publish := func(event frontend.Event) {
		t.Helper()
		if err := origin.Publish(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	// Flood each excluded event kind. None should consume the socket queue.
	for range 70 {
		publish(frontend.Event{Type: "WatchStateChanged", ViewerID: 7})
		publish(sessionEvent("SessionUpdated", s.public, nil))
		publish(activePlaybackEvent("SessionUpdated", s, &frontend.Timeline{State: "ended"}))
	}
	for _, step := range []struct {
		kind     string
		timeline *frontend.Timeline
	}{
		{"SessionStarted", nil},
		{"SessionUpdated", &frontend.Timeline{State: "playing", Position: 20 * time.Second}},
		{"SessionStopped", nil},
	} {
		publish(activePlaybackEvent(step.kind, s, step.timeline))
		for _, ch := range []<-chan frontend.Event{local, remote, friend} {
			select {
			case ev := <-ch:
				if ev.Type != step.kind || ev.PlaybackID != "tune" || ev.SessionID != "public" || ev.Session.Device.ID != "tv" || ev.Session.MediaPath != "" || ev.Session.Device.Client != "" {
					t.Fatalf("unexpected event %+v", ev)
				}
			case <-time.After(time.Second):
				t.Fatalf("missing %s", step.kind)
			}
		}
	}
	select {
	case ev := <-other:
		t.Fatalf("foreign playback leaked: %+v", ev)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestVelaPlaybackBrokerLifecycleUsesPublicAndSourceIDs(t *testing.T) {
	ctx := t.Context()
	hub := clusterbus.NewHub()
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	node, other := hub.Node("broker"), hub.Node("observer")
	events, remote := NewEventBus(node, active), NewEventBus(other, active)
	t.Cleanup(events.Close)
	t.Cleanup(remote.Close)
	db := store.OpenTest(t)
	progress := &fakeProgress{}
	blockedItem := core.MovieKey(30)
	hookEntered, releaseHook := make(chan struct{}), make(chan struct{})
	b, err := NewBroker(BrokerDeps{
		DB: db, Cluster: node, SurfacePolicy: testSessionPolicy, Events: events, Live: &fakeLive{},
		Playback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 2}, Transcoder: fakeBrokerTranscoder{},
		Progress: progress, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline: func(_ *core.Viewer, item core.RatingKey, _, _ time.Duration, _ string) {
			if item == blockedItem {
				close(hookEntered)
				<-releaseHook
			}
		},
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: k}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close(context.Background()) })
	defer func() {
		select {
		case <-releaseHook:
		default:
			close(releaseHook)
		}
	}()
	peer := &Broker{deps: BrokerDeps{Now: time.Now}, cluster: &brokerCluster{node: other, store: clusterStore{node: "observer", db: db}}}
	viewer, device := &core.Viewer{ID: 7}, core.Device{ID: "tv", Client: "secret"}
	stream, err := remote.Subscribe(ctx, frontend.EventScope{Viewer: viewer, Protocol: "plex", VelaPlaybackOnly: true})
	if err != nil {
		t.Fatal(err)
	}

	for _, target := range []struct {
		item    core.RatingKey
		channel string
	}{
		{item: core.MovieKey(10)},
		{item: core.EpisodeKey(15, 1, 2)},
		{channel: "channel"},
		{item: blockedItem},
	} {
		plan, err := b.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: "vela", Item: target.item, Channel: target.channel, Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}})
		if err != nil {
			t.Fatal(err)
		}
		opened, err := b.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: "vela", PlanID: plan.ID})
		if err != nil {
			t.Fatal(err)
		}
		bindings, err := peer.VelaPlaybackBindings(ctx, viewer)
		if err != nil || len(bindings) != 1 {
			t.Fatalf("cluster bindings %+v, err %v", bindings, err)
		}
		binding := bindings[0]
		if binding.SessionID != opened.ID || binding.SourceID == opened.ID || binding.Item != target.item || binding.Channel != target.channel {
			t.Fatalf("binding %+v for session %s", binding, opened.ID)
		}
		expect := func(kind string) {
			t.Helper()
			select {
			case event := <-stream:
				if event.Type != kind || event.SessionID != opened.ID || event.PlaybackID != binding.SourceID || event.Session.Device.ID != binding.DeviceID {
					t.Fatalf("unexpected %s event %+v for binding %+v", kind, event, binding)
				}
			case <-time.After(time.Second):
				t.Fatalf("missing %s for %+v", kind, binding)
			}
		}
		expect("SessionStarted")
		access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "vela"}
		// The worker of the playback before may still be letting go of the owner's gate. A
		// report is refused then before it has done anything, and the app sends the next one.
		report := func() error {
			return b.Report(ctx, access, opened.ID, frontend.Timeline{State: "playing", Position: time.Minute, Sequence: 1})
		}
		err = report()
		for deadline := time.Now().Add(10 * time.Second); errors.Is(err, frontend.ErrSessionBusy) && time.Now().Before(deadline); err = report() {
			time.Sleep(time.Millisecond)
		}
		if err != nil {
			t.Fatal(err)
		}
		var timelineDone <-chan struct{}
		if target.item == blockedItem {
			select {
			case <-hookEntered:
			case <-time.After(time.Second):
				t.Fatal("timeline hook did not start")
			}
			b.mu.Lock()
			timelineDone = b.timelineDone
			b.mu.Unlock()
		} else {
			expect("SessionUpdated")
		}
		if err := b.Stop(ctx, access, opened.ID); err != nil {
			t.Fatal(err)
		}
		expect("SessionStopped")
		if timelineDone != nil {
			close(releaseHook)
			select {
			case <-timelineDone:
			case <-time.After(time.Second):
				t.Fatal("timeline worker did not finish")
			}
			select {
			case event := <-stream:
				t.Fatalf("timeline resurrected stopped playback: %+v", event)
			case <-time.After(20 * time.Millisecond):
			}
		}
		if bindings, err := peer.VelaPlaybackBindings(ctx, viewer); err != nil || len(bindings) != 0 {
			t.Fatalf("stopped playback remains visible: %+v, %v", bindings, err)
		}
	}
	if progress.calls != 3 {
		t.Fatalf("want one progress write per VOD sample and none for Live TV, got %d", progress.calls)
	}
}
