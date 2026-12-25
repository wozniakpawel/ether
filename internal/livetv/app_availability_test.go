package livetv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlexHomeUsesAvailabilityPublishedDuringBuild(t *testing.T) {
	newService := func(t *testing.T) *Service {
		t.Helper()
		now := time.Date(2026, 2, 19, 12, 0, 0, 0, time.UTC)
		s := testService(t, Options{Now: func() time.Time { return now }})
		channel, err := s.SaveChannel(t.Context(), Channel{ID: "news", Name: "News", Number: "1", Kind: "iptv", Enabled: true,
			GuideID: "news-guide", GuideSourceID: "guide", StreamURL: "https://example.invalid/news"})
		if err != nil {
			t.Fatal(err)
		}
		insertRatedCatchUpProgramme(t, s, channel, "Current news", "PG", now.Add(-time.Hour), 2*time.Hour)
		return s
	}
	for _, name := range []string{"same revision", "policy changed"} {
		t.Run(name, func(t *testing.T) {
			s := newService(t)
			ctx := core.WithLiveApp(t.Context(), "plex")
			owner := &core.User{ID: 7, IsOwner: true}
			before, err := s.appAvailabilityInputs(ctx)
			if err != nil {
				t.Fatal(err)
			}

			unblock := make(chan struct{})
			release := sync.OnceFunc(func() { close(unblock) })
			defer release()
			holdAppAvailability(s, unblock)

			request := reqmemo.With(ctx)
			s.LiveHomeRevision(request, owner)
			pending := false
			request = core.WithHomeWorkPending(request, func() { pending = true })
			value, err := s.homeAvailability(request, owner)
			if err != nil || !pending || value.homeReady {
				t.Fatalf("Home before publication: ready=%t pending=%t err=%v", value.homeReady, pending, err)
			}

			changed := name == "policy changed"
			if changed {
				if err := s.SavePolicy(ctx, Policy{UserID: owner.ID, Disabled: true}); err != nil {
					t.Fatal(err)
				}
				after, err := s.appAvailabilityInputs(ctx)
				if err != nil || after.revision.lineup != before.revision.lineup || after.revision.policy == before.revision.policy {
					t.Fatalf("expected a policy-only revision change: before=%+v after=%+v err=%v", before.revision, after.revision, err)
				}
			}
			release()
			if err := s.WaitForAppAvailability(ctx, owner); err != nil {
				t.Fatal(err)
			}

			pending = false
			value, err = s.homeAvailability(request, owner)
			if err != nil || pending != changed || value.homeReady == changed || !changed && len(value.homeIDs) != 1 {
				t.Fatalf("Home after publication: ready=%t pending=%t err=%v", value.homeReady, pending, err)
			}
			if changed {
				current, err := s.homeAvailability(reqmemo.With(ctx), owner)
				if err != nil || current.visible || len(current.homeIDs) != 0 {
					t.Fatalf("Home after revocation: visible=%t IDs=%v err=%v", current.visible, current.homeIDs, err)
				}
			}
		})
	}

	t.Run("different audience at same revision", func(t *testing.T) {
		s := newService(t)
		ctx := core.WithLiveApp(t.Context(), "plex")
		owner := &core.User{ID: 7, IsOwner: true}
		if err := s.WaitForAppAvailability(ctx, owner); err != nil {
			t.Fatal(err)
		}
		request := reqmemo.With(ctx)
		if value, err := s.homeAvailability(request, owner); err != nil || !value.homeReady {
			t.Fatalf("owner Home: ready=%t err=%v", value.homeReady, err)
		}

		unblock := make(chan struct{})
		defer close(unblock)
		holdAppAvailability(s, unblock)
		viewer := &core.User{ID: owner.ID, MaxContentRating: "G"}
		pending := false
		value, err := s.homeAvailability(core.WithHomeWorkPending(request, func() { pending = true }), viewer)
		if err != nil || !pending || value.homeReady || len(value.homeIDs) != 0 {
			t.Fatalf("changed audience: ready=%t pending=%t IDs=%v err=%v", value.homeReady, pending, value.homeIDs, err)
		}
	})
}

// A Home prepared ahead has its channels at the first look, also when a guide was
// still warming at the first check.
func TestPreparedHomeHasItsChannelsAtOnce(t *testing.T) {
	now := time.Date(2026, 2, 19, 12, 0, 0, 0, time.UTC)
	s := testService(t, Options{Now: func() time.Time { return now }})
	channel, err := s.SaveChannel(t.Context(), Channel{ID: "news", Name: "News", Number: "1", Kind: "iptv", Enabled: true,
		GuideID: "news-guide", GuideSourceID: "guide", StreamURL: "https://example.invalid/news"})
	if err != nil {
		t.Fatal(err)
	}
	insertRatedCatchUpProgramme(t, s, channel, "Current news", "PG", now.Add(-time.Hour), 2*time.Hour)
	ctx := core.WithLiveApp(t.Context(), "plex")
	look := func(viewer *core.User) (ready, pending bool) {
		value, err := s.homeAvailability(core.WithHomeWorkPending(reqmemo.With(ctx), func() { pending = true }), viewer)
		if err != nil {
			t.Fatal(err)
		}
		return value.homeReady, pending
	}
	owner, friend, warming := &core.User{ID: 7, IsOwner: true}, &core.User{ID: 8}, &core.User{ID: 9}
	if err := s.PrepareHome(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if ready, pending := look(owner); !ready || pending {
		t.Errorf("prepared: ready %t, pending %t", ready, pending)
	}
	if ready, pending := look(friend); ready || !pending {
		t.Errorf("not prepared: ready %t, pending %t", ready, pending)
	}
	// The first check met a guide that was not ready.
	if err := s.WaitForAppAvailability(ctx, warming); err != nil {
		t.Fatal(err)
	}
	c := &s.appAvailability
	c.mu.Lock()
	entry := c.entries[availabilityAudience(ctx, warming)]
	entry.availability.homeReady, entry.guideWait, entry.guideSeen = false, true, c.guidesWarmed.Load()
	c.mu.Unlock()
	time.AfterFunc(10*time.Millisecond, s.noteGuideWarmed)
	if err := s.PrepareHome(ctx, warming); err != nil {
		t.Fatal(err)
	}
	if ready, _ := look(warming); !ready {
		t.Error("still without channels after the guide was ready")
	}
	short, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.PrepareHome(short, &core.User{ID: 10}); err == nil {
		t.Error("a stop did not end it")
	}
}

func TestAppAvailabilityOffersLiveTVUntilViewerCheckCompletes(t *testing.T) {
	s := testService(t, Options{})
	ctx := core.WithLiveApp(t.Context(), "vela")
	viewer := &core.User{ID: 7}
	if visible, _ := s.AppAvailability(ctx, viewer); visible {
		t.Fatal("empty server advertised Live TV")
	}
	saveAccessChannels(t, s, "a")
	if err := s.SavePolicy(ctx, Policy{UserID: viewer.ID, Restricted: true}); err != nil {
		t.Fatal(err)
	}

	// Hold the worker so the first request always observes a cold cache.
	unblock := make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	defer release()
	holdAppAvailability(s, unblock)
	if visible, archiveDays := s.AppAvailability(ctx, viewer); !visible || archiveDays != 0 {
		t.Fatalf("cold availability = %v, %d archive days", visible, archiveDays)
	}

	release()
	if err := s.WaitForAppAvailability(ctx, viewer); err != nil {
		t.Fatal(err)
	}
	if visible, _ := s.AppAvailability(ctx, viewer); visible {
		t.Fatal("Live TV remained advertised after confirming no visible channels")
	}
}

// holdAppAvailability keeps both workers from their next check until unblock is closed.
func holdAppAvailability(s *Service, unblock <-chan struct{}) {
	c := &s.appAvailability
	var held sync.WaitGroup
	held.Add(2)
	c.mu.Lock()
	for range 2 {
		c.awaited = append(c.awaited, func() { held.Done(); <-unblock })
		c.wakeAwaited <- struct{}{}
	}
	c.mu.Unlock()
	held.Wait()
}

// After a start the rows of several viewers are worked out ahead. Whoever opens Home
// meanwhile doesn't wait for them, also where their own rows are in that line.
func TestAnOpenHomeGoesBeforeRowsPreparedAhead(t *testing.T) {
	for _, inLine := range []bool{false, true} {
		now := time.Date(2026, 2, 19, 12, 0, 0, 0, time.UTC)
		s := testService(t, Options{Now: func() time.Time { return now }})
		ctx := core.WithLiveApp(t.Context(), "plex")
		channel, err := s.SaveChannel(ctx, Channel{ID: "news", Name: "News", Number: "1", Kind: "iptv", Enabled: true,
			GuideID: "news-guide", GuideSourceID: "guide", StreamURL: "https://example.invalid/news"})
		if err != nil {
			t.Fatal(err)
		}
		insertRatedCatchUpProgramme(t, s, channel, "Current news", "PG", now.Add(-time.Hour), 2*time.Hour)
		owner := &core.User{ID: 7, IsOwner: true}
		// The first of those prepared ahead hangs on its disk.
		begun, disk := make(chan struct{}), make(chan struct{})
		s.appAvailability.enqueue(func() { close(begun); <-disk })
		<-begun
		ahead := make(chan error, 3)
		others := []*core.User{{ID: 8}, {ID: 9}}
		if inLine {
			others = append(others, owner)
		}
		for i, u := range others {
			go func() { ahead <- s.PrepareHome(ctx, u) }()
			for deadline := t.Context(); ; {
				s.appAvailability.mu.Lock()
				n := len(s.appAvailability.queue)
				s.appAvailability.mu.Unlock()
				if n == i+1 {
					break
				}
				if deadline.Err() != nil {
					t.Fatal("not in line")
				}
				time.Sleep(time.Millisecond)
			}
		}
		pending := false
		look := func() bool {
			pending = false
			value, err := s.homeAvailability(core.WithHomeWorkPending(reqmemo.With(ctx), func() { pending = true }), owner)
			if err != nil {
				t.Fatal(err)
			}
			return value.homeReady
		}
		look()
		if err := s.WaitForAppAvailability(ctx, owner); err != nil {
			t.Fatal(err)
		}
		if ready := look(); !ready || pending {
			t.Errorf("own rows in line %t: ready %t, pending %t while others are prepared", inLine, ready, pending)
		}
		s.appAvailability.mu.Lock()
		for _, u := range others[:2] {
			if s.appAvailability.entries[availabilityAudience(ctx, u)].check == nil {
				t.Errorf("own rows in line %t: viewer %d was served before", inLine, u.ID)
			}
		}
		s.appAvailability.mu.Unlock()
		close(disk)
		for range others {
			if err := <-ahead; err != nil {
				t.Error(err)
			}
		}
		for idle := s.AppAvailabilityIdle(); idle != nil; idle = s.AppAvailabilityIdle() {
			<-idle
		}
	}
}

func TestAppAvailabilityShutdownReleasesQueuedChecks(t *testing.T) {
	// Queue single and batched reads before starting the worker so shutdown always
	// races outstanding work, independent of scheduler timing.
	s := &Service{o: Options{DB: store.OpenTest(t)}}
	s.hasChannels.Store(true)
	s.appAvailability.entries = make(map[appAudience]*appAvailabilityEntry)
	s.appAvailability.wake = make(chan struct{}, 1)
	s.appAvailability.wakeAwaited = make(chan struct{}, 2)
	s.appAvailabilityDone = make(chan struct{})
	s.appAvailabilityContext, s.appAvailabilityCancel = context.WithCancel(t.Context())
	defer s.appAvailabilityCancel()
	ctx := core.WithLiveApp(t.Context(), "vela")
	viewer := &core.User{ID: 7}
	_, check, err := s.readAppAvailability(ctx, viewer, availabilityAudience(ctx, viewer))
	if err != nil || check == nil {
		t.Fatalf("queue viewer %d: check=%v err=%v", viewer.ID, check, err)
	}
	checks := []*appAvailabilityCheck{check}
	page := []*core.User{{ID: 8}, {ID: 9}}
	s.AppAvailabilityMany(ctx, page)
	for _, viewer := range page {
		entry := s.appAvailability.entries[availabilityAudience(ctx, viewer)]
		if entry == nil || entry.check == nil {
			t.Fatalf("missing queued batch check for %d", viewer.ID)
		}
		checks = append(checks, entry.check)
	}
	idle := s.AppAvailabilityIdle()
	if idle == nil {
		t.Fatal("queued checks did not register activity")
	}
	s.appAvailabilityCancel()
	s.runAppAvailability()
	select {
	case <-idle:
	default:
		t.Fatal("shutdown left availability busy")
	}
	for _, check := range checks {
		select {
		case <-check.done:
			if !errors.Is(check.err, context.Canceled) {
				t.Fatalf("queued check returned %v", check.err)
			}
		default:
			t.Fatal("shutdown stranded a viewer check")
		}
	}
	viewer = &core.User{ID: 10}
	_, check, err = s.readAppAvailability(ctx, viewer, availabilityAudience(ctx, viewer))
	if !errors.Is(err, context.Canceled) || check != nil || s.AppAvailabilityIdle() != nil {
		t.Fatalf("read after shutdown: check=%v err=%v", check, err)
	}
}

func TestManagedAvailabilityBatchPreparesViewerHome(t *testing.T) {
	now := time.Date(2026, 2, 19, 12, 0, 0, 0, time.UTC)
	s := testService(t, Options{Now: func() time.Time { return now }})
	ctx := core.WithLiveApp(t.Context(), "jellyfin")
	channel, err := s.SaveChannel(ctx, Channel{ID: "news", Name: "News", Group: "News", Number: "1", Kind: "iptv", Enabled: true, GuideID: "news-guide", GuideSourceID: "guide", StreamURL: "https://example.invalid/news"})
	if err != nil {
		t.Fatal(err)
	}
	insertRatedCatchUpProgramme(t, s, channel, "Current news", "PG", now.Add(-time.Hour), 2*time.Hour)
	insertRatedCatchUpProgramme(t, s, channel, "Later news", "R", now.Add(time.Hour), time.Hour)
	allowed := &core.User{ID: 7, MaxContentRating: "PG"}
	ratingBlocked := &core.User{ID: 8, MaxContentRating: "G"}
	disabled := &core.User{ID: 9}
	noHistory := &core.User{ID: 10, MaxContentRating: "PG"}
	if err := s.SavePolicy(ctx, Policy{UserID: disabled.ID, Disabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.o.DB.ExecContext(ctx, `INSERT INTO stats_plays
		(id,user_id,rating_key,username,title,platform,device,decision,started,updated,channel_id,watched_ms)
		VALUES('played-news',?,1,'','','','','',?,0,?,60000)`, allowed.ID, now.Unix(), channel.ID); err != nil {
		t.Fatal(err)
	}

	unblock := make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	defer release()
	holdAppAvailability(s, unblock)
	listCtx, stats := store.WithQueryStats(ctx)
	stats.TrackAllStatements()
	before := s.policyReads.Load()
	viewers := []*core.User{allowed, ratingBlocked, disabled, noHistory}
	if visible := s.AppAvailabilityMany(listCtx, viewers); visible[allowed.ID] || visible[ratingBlocked.ID] || !visible[disabled.ID] || visible[noHistory.ID] {
		t.Fatalf("list did not return the cold availability flags: %v", visible)
	}
	idle := s.AppAvailabilityIdle()
	if idle == nil {
		t.Fatal("list did not queue Home preparation")
	}
	release()
	select {
	case <-idle:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	if reads := s.policyReads.Load() - before; reads != 1 {
		t.Fatalf("list worker read policy %d times, want one batch", reads)
	}
	var guideReads, historyReads, trendingReads int64
	for _, statement := range stats.Statements() {
		if strings.Contains(statement.SQL, "WITH ch(source_id, channel_id)") {
			guideReads += statement.Count
		}
		if strings.Contains(statement.SQL, "channel_id,genres,hour,watched_ms FROM") {
			historyReads += statement.Count
		}
		if strings.Contains(statement.SQL, "GROUP BY channel_id HAVING SUM(watched_ms)>0") {
			trendingReads += statement.Count
		}
	}
	if guideReads != 1 {
		t.Fatalf("list request recorded %d guide reads, want one batch", guideReads)
	}
	if historyReads != 1 || trendingReads != 1 {
		t.Fatalf("list request recorded %d history and %d trending reads, want one of each", historyReads, trendingReads)
	}
	if visible := s.AppAvailabilityMany(ctx, viewers); !visible[allowed.ID] || visible[ratingBlocked.ID] || visible[disabled.ID] || !visible[noHistory.ID] {
		t.Fatalf("list mixed viewer policies: %v", visible)
	}
	onNow, airings, err := s.HomeOnNow(ctx, allowed, now, now.Add(3*time.Hour), homeChannelLimit)
	if err != nil || len(onNow) != 1 || len(airings) != 1 || airings[0].Item.Title != "Current news" {
		t.Fatalf("Home did not reuse the prepared On Now selection: %v, %v, %v", onNow, airings, err)
	}
	rows, err := s.HomeLiveRows(ctx, allowed, now, now.Add(time.Hour), homeChannelLimit, "live-news")
	if err != nil || len(rows["live-news"].Channels) != 1 || len(rows["live-news"].Programmes) != 1 || rows["live-news"].Programmes[0].Item.Title != "Current news" {
		t.Fatalf("Home did not reuse the prepared ranking: %v, %v", rows, err)
	}
	for _, viewer := range []*core.User{allowed, noHistory} {
		rows, err := s.HomeLiveRows(ctx, viewer, now, now.Add(time.Hour), homeChannelLimit, core.LiveHomeForYou)
		row := rows[core.LiveHomeForYou]
		if err != nil || len(row.Channels) != 1 || row.Channels[0].ID != channel.ID || row.TrendingFallback != (viewer.ID == noHistory.ID) {
			t.Fatalf("For You for viewer %d: %+v, %v", viewer.ID, row, err)
		}
	}
	later := now.Add(time.Hour)
	if channels, _, err := s.HomeOnNow(ctx, allowed, later, later.Add(time.Hour), homeChannelLimit); err != nil || len(channels) != 0 {
		t.Fatalf("Home retained an admission decision across an airing change: %v, %v", channels, err)
	}
}

func TestHomeOnNowUsesPreparedSelection(t *testing.T) {
	s := testService(t, Options{})
	ctx := core.WithLiveApp(t.Context(), "vela")
	viewer := &core.User{ID: 7}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for n := 1; n <= 160; n++ {
		id := fmt.Sprintf("channel-%d", n)
		data, err := json.Marshal(Channel{ID: id, Number: strconv.Itoa(n), Name: id, Kind: "iptv", Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_channels(id,data) VALUES(?,?)`, id, data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Direct SQL bypasses the lineup commit path; read channel existence as a commit would.
	s.enabled(ctx)
	now := s.o.Now()
	prepare := func() {
		t.Helper()
		if err := s.WaitForAppAvailability(ctx, viewer); err != nil {
			t.Fatal(err)
		}
	}
	read := func() []Channel {
		t.Helper()
		ctx, stats := store.WithQueryStats(ctx)
		channels, _, err := s.HomeOnNow(ctx, viewer, now, now.Add(time.Hour), homeChannelLimit)
		if err != nil {
			t.Fatal(err)
		}
		if stats.MaxRows() > homeChannelLimit || stats.Queries() > 20 {
			t.Fatalf("unbounded Home live read: %d queries, up to %d rows", stats.Queries(), stats.MaxRows())
		}
		return channels
	}

	prepare()
	first := s.HomeOnNowRevision(ctx, viewer)
	if channels := read(); first == "" || len(channels) != homeChannelLimit || channels[0].ID != "channel-1" {
		t.Fatalf("unexpected first Home selection, revision %q, channels %d", first, len(channels))
	}
	// A title changed somewhere, and the new check has to wait. Nothing is pending.
	unblock := make(chan struct{})
	holdAppAvailability(s, unblock)
	if _, err := s.o.DB.ExecContext(ctx, `UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	pending := false
	for range 2 {
		channels, _, err := s.HomeOnNow(core.WithHomeWorkPending(ctx, func() { pending = true }), viewer, now, now.Add(time.Hour), homeChannelLimit)
		if err != nil || pending || len(channels) != homeChannelLimit || s.HomeOnNowRevision(ctx, viewer) != first {
			t.Fatalf("after a change to a title: %d channels, pending %t, %v", len(channels), pending, err)
		}
	}
	if err := s.SavePolicy(ctx, Policy{UserID: viewer.ID, Restricted: true, Channels: []string{"channel-160"}}); err != nil {
		t.Fatal(err)
	}
	if channels := read(); len(channels) != 0 {
		t.Fatalf("channels the viewer may not see now: %+v", channels)
	}
	close(unblock)
	prepare()
	if channels := read(); len(channels) != 1 || channels[0].ID != "channel-160" || s.HomeOnNowRevision(ctx, viewer) == first {
		t.Fatalf("Home selection survived a policy change: %+v", channels)
	}
}

// Somebody comes home in the evening: what the last shortlist names is over. The row is
// pending until the next one is made, whether a title changed meanwhile or not.
func TestLiveRowsArePendingOnceTheirProgrammeIsOver(t *testing.T) {
	for _, changed := range []bool{false, true} {
		for _, later := range []time.Duration{0, time.Hour} {
			now := time.Date(2026, 2, 19, 12, 0, 0, 0, time.UTC)
			var passed atomic.Int64
			s := testService(t, Options{Now: func() time.Time { return now.Add(time.Duration(passed.Load())) }})
			ctx := core.WithLiveApp(t.Context(), "plex")
			c, err := s.SaveChannel(ctx, Channel{ID: "news", Name: "News", Group: "News", Number: "1", Kind: "iptv", Enabled: true, GuideID: "news-guide", GuideSourceID: "guide", StreamURL: "https://example.invalid/news"})
			if err != nil {
				t.Fatal(err)
			}
			insertRatedCatchUpProgramme(t, s, c, "First", "PG", now.Add(-time.Hour), 2*time.Hour)
			insertRatedCatchUpProgramme(t, s, c, "Second", "PG", now.Add(time.Hour), time.Hour)
			u := &core.User{ID: 7}
			if _, err := s.o.DB.ExecContext(ctx, `INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,channel_id,watched_ms)
				VALUES('p',?,1,'','','','','',?,0,?,60000)`, u.ID, now.Unix(), c.ID); err != nil {
				t.Fatal(err)
			}
			settle := func() {
				if err := s.WaitForAppAvailability(ctx, u); err != nil {
					t.Fatal(err)
				}
				for idle := s.AppAvailabilityIdle(); idle != nil; idle = s.AppAvailabilityIdle() {
					<-idle
				}
			}
			check := func(when string, want int, wantPending bool) {
				t.Helper()
				pending := false
				rows, err := s.HomeLiveRows(core.WithHomeWorkPending(ctx, func() { pending = true }), u, s.o.Now(), s.o.Now().Add(time.Hour), homeChannelLimit, core.LiveHomeForYou)
				if got := len(rows[core.LiveHomeForYou].Channels); err != nil || got != want || pending != wantPending {
					t.Errorf("title changed %t, %s later, %s: %d channels, pending %t, %v", changed, later, when, got, pending, err)
				}
			}
			settle()
			check("at first", 1, false)
			unblock := make(chan struct{})
			holdAppAvailability(s, unblock)
			passed.Store(int64(later))
			s.ExpireAppAvailability()
			if changed {
				if _, err := s.o.DB.ExecContext(ctx, `UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`); err != nil {
					t.Fatal(err)
				}
			}
			if later == 0 {
				check("while the check waits", 1, false)
			} else {
				check("while the check waits", 0, true)
			}
			before := s.appAvailabilityFor(ctx, u).liveRowsRevision
			close(unblock)
			settle()
			check("afterwards", 1, false)
			// A reader who had the old shortlist asks after the check has ended.
			if got := s.selectionPending(ctx, u, before); got != (later > 0) {
				t.Errorf("title changed %t, %s later: the shortlist has changed since: %t", changed, later, got)
			}
		}
	}
}
