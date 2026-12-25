package sessions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSubtitleIntentFencesManualOffAndPublication(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	s := NewSubtitleIntents(db)
	key := core.MovieKey(1)
	before, err := s.Snapshot(ctx, 1, key)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Record(ctx, 1, key, true); err != nil {
		t.Fatal(err)
	}
	called := false
	if err = s.Publish(ctx, 1, key, before, func() error { called = true; return nil }); !errors.Is(err, core.ErrSourceChanged) || called {
		t.Fatal("manual off overwritten", called, err)
	}
	if err = s.Record(ctx, 1, key, false); err != nil {
		t.Fatal(err)
	}
	reset, err := s.Snapshot(ctx, 1, key)
	if err != nil || reset.Manual || reset.Revision <= before.Revision {
		t.Fatal(reset, err)
	}
	if err = s.Publish(ctx, 1, key, before, func() error { t.Fatal("reset revived stale work"); return nil }); !errors.Is(err, core.ErrSourceChanged) {
		t.Fatal(err)
	}
	// A separate node's manual writer cannot pass the final publication fence.
	done := make(chan error, 1)
	err = s.Publish(ctx, 1, key, reset, func() error {
		go func() { done <- NewSubtitleIntents(db).Record(ctx, 1, key, true) }()
		select {
		case err := <-done:
			t.Fatalf("writer passed fence: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(mustCome):
		t.Fatal("manual writer not released")
	}
	after, err := s.Snapshot(ctx, 1, key)
	if err != nil || !after.Manual {
		t.Fatal(after, err)
	}
	if err = s.Publish(ctx, 1, key, after, func() error { t.Fatal("manual choice published"); return nil }); err == nil {
		t.Fatal("manual snapshot accepted")
	}
}

// A listed track may be published beside a manual choice, but not past a new one.
func TestPublishListedBesideAManualChoice(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	s, key := NewSubtitleIntents(db), core.MovieKey(1)
	if err := s.Record(ctx, 1, key, true); err != nil {
		t.Fatal(err)
	}
	picked, err := s.Snapshot(ctx, 1, key)
	if err != nil {
		t.Fatal(err)
	}
	called := 0
	publish := func() error { called++; return nil }
	if err := s.Publish(ctx, 1, key, picked, publish); err == nil || called != 0 {
		t.Fatalf("a track to select was published beside the choice: %d %v", called, err)
	}
	if err := s.PublishListed(ctx, 1, key, picked, publish); err != nil || called != 1 {
		t.Fatalf("not published beside the choice: %d %v", called, err)
	}
	if after, err := s.Snapshot(ctx, 1, key); err != nil || after != picked {
		t.Fatalf("publishing changed the choice: %+v (%v)", after, err)
	}
	if err := s.Record(ctx, 1, key, true); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishListed(ctx, 1, key, picked, publish); !errors.Is(err, core.ErrSourceChanged) || called != 1 {
		t.Fatalf("published past a newer choice: %d %v", called, err)
	}
}

// The choice a play request carries is written in the background. The play's own
// worker starts after it, or it would be fenced off by it.
func TestSubtitleWorkerWaitsForThePlaysOwnChoice(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir()) // writes are queued on a file only
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b, _, access, sid := subtitleObservationBroker(t, db)
	intents, seen := NewSubtitleIntents(db), make(chan SubtitleIntent, 1)
	b.deps.OnActualPlaying = func(ctx context.Context, _ *Broker, start PlayingSubtitleSession) {
		intent, _ := intents.Snapshot(ctx, start.Access.Viewer.ID, start.Item)
		seen <- intent
	}
	// The queue is held while the play's choice waits in it.
	writing, release := make(chan struct{}), make(chan struct{})
	b.deliveryWrites.Enqueue("hold", func(context.Context) error { close(writing); <-release; return nil })
	<-writing
	if err := b.recordStartSubtitleIntent(ctx, access.Viewer.ID, core.MovieKey(42)); err != nil {
		t.Fatal(err)
	}
	stored := b.deliveryWrites.Settled(subtitleIntentKey(access.Viewer.ID, core.MovieKey(42)))
	if stored == nil {
		t.Fatal("the choice is not queued")
	}
	b.mu.Lock()
	s := *b.sessions[sid]
	b.mu.Unlock()
	if !b.startSubtitleWork(&s, access, "", nil, nil) {
		t.Fatal("no worker")
	}
	close(release)
	if intent := <-seen; !intent.Manual {
		t.Errorf("the worker read %+v, want the manual choice", intent)
	}
	select {
	case <-stored:
	default:
		t.Error("the worker ran before the choice was stored")
	}
}
