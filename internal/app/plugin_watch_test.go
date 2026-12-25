package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlexTreeWatchEventsShareEpisodeOrderRead(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	show := core.ShowKey(100)
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_episode_order(show_key,provider,order_kind) VALUES (?, ?, ?)`, show, core.MetadataTMDB, core.OrderAired); err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	first, second := core.EpisodeKey(100, 1, 1), core.EpisodeKey(100, 1, 2)
	showIDs := core.IDs{TMDB: 100, TVDB: 200, IMDB: "tt0000200"}
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := cat.UpsertDetailedTitles(ctx, []core.Title{
		{Key: show, Type: core.TypeShow, Title: "Series", IDs: showIDs, Released: released},
		{Key: first, Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 1, Title: "First", Released: released},
		{Key: second, Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 2, Title: "Second", Released: released},
	}); err != nil {
		t.Fatal(err)
	}

	watch := state.New(db, state.Options{})
	defer watch.Close(ctx)
	a := &App{catalog: cat, state: watch, eventBus: events.NewBus(events.BusOptions{Registry: events.NewBuiltinRegistry()})}
	defer a.eventBus.Close()
	unsub := watch.SubscribeWithReadContext(ctx, a.onStateEvent)
	defer unsub()
	sub := a.eventBus.Subscribe(events.SubscriptionOptions{Patterns: []string{events.EventViewerWatchWatched, events.EventViewerWatchScrobbled}})
	defer sub.Unsubscribe()

	measured, stats := store.WithQueryStats(ctx)
	stats.TrackAllStatements()
	origin := state.Origin{Surface: "plex", SuppressMetadataRefresh: true}
	const viewer = 7
	if err := watch.ScrobbleTree(state.WithOrigin(measured, origin), viewer, show, []core.RatingKey{first, second}, true); err != nil {
		t.Fatal(err)
	}
	if err := watch.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	for i, key := range []core.RatingKey{first, second} {
		for _, kind := range []string{events.EventViewerWatchWatched, events.EventViewerWatchScrobbled} {
			select {
			case ev := <-sub.C():
				p := decodePayload[events.ViewerWatchScrobbledPayload](t, ev)
				if ev.Type != kind || ev.Correlation.ViewerID != viewer || ev.Correlation.TitleID != key.String() ||
					p.Episode == nil || *p.Episode != i+1 || p.Season == nil || *p.Season != 1 ||
					p.TVDBID != showIDs.TVDB || p.IMDBID != showIDs.IMDB || p.Surface != "plex" || !p.Watched {
					t.Fatalf("unexpected %s payload for %s: %+v", ev.Type, key, p)
				}
				if store.QueryStatsFrom(ev.CarryQueryStats(ctx)) != stats {
					t.Fatal("event delivery lost the watch request's SQL accounting")
				}
			default:
				t.Fatalf("missing %s for %s", kind, key)
			}
		}
	}
	select {
	case ev := <-sub.C():
		t.Fatalf("unexpected extra event: %+v", ev)
	default:
	}
	var projections int64
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, "LEFT JOIN catalog_episode_order o ON o.show_key=t.key") {
			projections += stmt.Count
		}
	}
	if projections != 1 {
		t.Fatalf("request recorded %d show-order reads, want 1", projections)
	}
}

func TestPluginWatchStateHostAndEvents(t *testing.T) {
	a := setupTestAppWith(t, true, Options{fixtureDisablePluginWriteChunkBudget: true})
	ctx := context.Background()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}

	const writer = "test.watch.writer"
	const observer = "test.watch.observer"
	mgr := a.pluginsRT.mgr
	for _, id := range []string{writer, observer} {
		manifest, err := json.Marshal(map[string]any{
			"id": id, "name": "Watch sync", "version": "1.0.0", "description": "Watch sync.",
			"ether": map[string]any{
				"protocol": 1, "kind": "extension", "summary": "Watch sync",
				"runtime":      map[string]any{"kind": "hosted", "entry": "plugin.js"},
				"capabilities": []string{"events"},
				"permissions":  map[string]any{"viewers": map[string]string{"identity": "granted_viewers", "write_watch_state": "granted_viewers"}},
				"contributes":  map[string]any{"events": map[string]any{"subscribe": []string{events.EventViewerWatchScrobbled, plugins.EventPlaybackCompleted}}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		preview, err := mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: manifest, Files: map[string][]byte{
			"plugin.js": []byte(`function handle(req) {
				if (req.path === "/set") ether.viewers.setWatchState(req.body);
				return {status: 200, body: {status: "ok", ack: []}};
			}`),
		}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.Install(ctx, preview, plugins.InstallOptions{Grants: plugins.Grants{Viewers: []int64{viewer.ID}}}); err != nil {
			t.Fatal(err)
		}
	}
	lib, err := a.libraries.UpsertPluginLibrary(ctx, writer, "tracks", libraries.PluginLibraryDecl{Name: "Tracks"})
	if err != nil {
		t.Fatal(err)
	}
	items := a.pluginsRT.pluginitems
	if _, err := items.UpsertKind(ctx, writer, lib.ID, plugins.MediaKindMeta{
		Key: "tracks", Media: string(core.MediaClassMusic),
		Levels: []plugins.KindLevel{{Key: "track", Role: string(core.MediaRoleTrack), Playable: true}},
	}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := items.UpsertItems(ctx, writer, "tracks", []core.KindItem{{ID: "track-1", Level: "track", Title: "Fixture", Playable: true}}); err != nil {
		t.Fatal(err)
	}
	ref := core.NewItemRef(writer, "tracks", "track-1")
	item, _, err := items.GetByRef(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.HostFor(observer).SetWatchState(ctx, viewer.ID, string(ref), true); !errors.Is(err, plugins.ErrNotFound) {
		t.Fatalf("foreign item write: %v", err)
	}

	revision := func() experience.WatchRevision {
		t.Helper()
		rev, err := experience.ReadWatchRevision(ctx, a.db, viewer.ID, a.state.PendingWatchRevision(viewer.ID))
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	before := revision()
	sub := a.EventBus().Subscribe(events.SubscriptionOptions{Patterns: []string{events.EventViewerWatchScrobbled}})
	defer sub.Unsubscribe()
	waitForWatchEvent := func() events.Envelope {
		t.Helper()
		event, ok := <-sub.C()
		if !ok {
			t.Fatal("watch event subscription closed")
		}
		return event
	}
	// An event goes out without what could not be looked up within two seconds, which a
	// slow machine can need. Then the mark is taken back and set again. What is missing
	// from an event that came sooner is a fault.
	watchEvent := func(mark func(watched bool) error, watched bool, whole func(events.ViewerWatchScrobbledPayload) bool) (events.Envelope, events.ViewerWatchScrobbledPayload) {
		t.Helper()
		set := func(watched bool) (events.Envelope, events.ViewerWatchScrobbledPayload) {
			t.Helper()
			if err := mark(watched); err != nil {
				t.Fatal(err)
			}
			ev := waitForWatchEvent()
			payload := decodePayload[events.ViewerWatchScrobbledPayload](t, ev)
			if payload.Watched != watched {
				t.Fatalf("marked watched=%t, event %+v", watched, payload)
			}
			return ev, payload
		}
		for range 20 {
			start := time.Now()
			ev, payload := set(watched)
			if whole(payload) || time.Since(start) < 2*time.Second {
				return ev, payload
			}
			set(!watched)
		}
		t.Fatal("no watch event had its title")
		return events.Envelope{}, events.ViewerWatchScrobbledPayload{}
	}
	named := func(p events.ViewerWatchScrobbledPayload) bool { return p.ItemRef != "" }
	ev, payload := watchEvent(func(watched bool) error {
		body, err := json.Marshal(map[string]any{"viewerId": viewer.ID, "titleId": ref, "watched": watched})
		if err != nil {
			return err
		}
		resp, err := mgr.Call(ctx, writer, plugins.Request{Method: "POST", Path: "/set", Body: body})
		if err == nil && resp.Status != 200 {
			err = fmt.Errorf("setWatchState: status %d", resp.Status)
		}
		return err
	}, true, named)
	if ev.Source != "plugin:"+writer || payload.Source != "plugin" || payload.State != "watched" ||
		!payload.Watched || payload.ViewerID != viewer.ID || payload.TitleKey != item.Key.String() || payload.ItemRef != string(ref) {
		t.Fatalf("plugin watch event: %+v", payload)
	}
	if status, err := a.state.Get(ctx, viewer.ID, item.Key); err != nil || !state.IsWatched(status) || revision() == before {
		t.Fatalf("watch state or revision did not change: %+v, %v", status, err)
	}

	// Run the same bridge handler synchronously to verify recipient projection
	// and suppression without relying on the background outbox's tick.
	mgr.HandleBusEvent(ctx, ev)
	readDelivery := func(plugin, eventID string) events.ViewerWatchScrobbledPayload {
		t.Helper()
		var raw []byte
		if err := a.db.QueryRowContext(ctx, "SELECT payload FROM plugins_outbox WHERE plugin=? AND event_id=?", plugin, eventID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var delivery plugins.Event
		if err := json.Unmarshal(raw, &delivery); err != nil {
			t.Fatal(err)
		}
		return decodePayload[events.ViewerWatchScrobbledPayload](t, events.Envelope{Payload: delivery.Payload})
	}
	if got := readDelivery(observer, ev.ID); got.ItemRef != "" || got.ViewerID != viewer.ID || got.State != "watched" {
		t.Fatalf("observer delivery: %+v", got)
	}
	var echoes int
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM plugins_outbox WHERE plugin=?", writer).Scan(&echoes); err != nil || echoes != 0 {
		t.Fatalf("echoes = %d, err %v", echoes, err)
	}

	manual, _ := watchEvent(func(watched bool) error {
		ctx := state.WithOrigin(ctx, state.Origin{Surface: "vela"})
		if watched {
			return a.state.Scrobble(ctx, viewer.ID, item.Key)
		}
		return a.state.Unscrobble(ctx, viewer.ID, item.Key)
	}, false, named)
	if manual.Source != "state" {
		t.Fatalf("manual event came from %q", manual.Source)
	}
	mgr.HandleBusEvent(ctx, manual)
	if got := readDelivery(writer, manual.ID); got.ItemRef != string(ref) || got.State != "unwatched" || got.Source != "manual" {
		t.Fatalf("owner delivery: %+v", got)
	}

	// A catalogue episode can be written by rating key, and the event
	// carries the series IDs plus the coordinates of its special.
	show := core.ShowKey(124)
	episode := core.EpisodeKey(124, 0, 2)
	ids := core.IDs{TMDB: 124, TVDB: 246, IMDB: "tt1234567"}
	aired := time.Now().AddDate(-1, 0, 0)
	for _, title := range []core.Title{
		{Key: show, Type: core.TypeShow, Title: "Fixture show", IDs: ids, Released: aired},
		{Key: episode, Type: core.TypeEpisode, Title: "Fixture special", ShowKey: show, ShowIDs: ids, Episode: 2, Released: aired},
	} {
		if err := a.catalog.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
	}
	catalogue, got := watchEvent(func(watched bool) error {
		return mgr.HostFor(writer).SetWatchState(ctx, viewer.ID, episode.String(), watched)
	}, true, func(p events.ViewerWatchScrobbledPayload) bool { return p.TVDBID != 0 && p.IMDBID != "" })
	if catalogue.Correlation.TitleID != episode.String() || got.TMDBID != ids.TMDB || got.TVDBID != ids.TVDB || got.IMDBID != ids.IMDB ||
		got.Season == nil || *got.Season != 0 || got.Episode == nil || *got.Episode != 2 || got.ItemRef != "" {
		t.Fatalf("catalogue delivery: %+v", got)
	}
}
