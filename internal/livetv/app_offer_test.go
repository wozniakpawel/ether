package livetv

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type memoryOffers struct {
	mu   sync.Mutex
	rows map[string][]byte
}

func (m *memoryOffers) LoadLiveOffers(_ context.Context, app string, viewers []int64) (map[int64][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[int64][]byte{}
	for _, id := range viewers {
		if body := m.rows[fmt.Sprint(app, id)]; body != nil {
			out[id] = body
		}
	}
	return out, nil
}

func (m *memoryOffers) SaveLiveOffer(_ context.Context, app string, viewer int64, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows[fmt.Sprint(app, viewer)] = body
	return nil
}

func TestLiveTVIsOfferedToAChildWithoutComingAndGoing(t *testing.T) {
	now := time.Date(2026, 2, 19, 18, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(now.Unix())
	pass := func(d time.Duration) { clock.Add(int64(d / time.Second)) }
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	offers := &memoryOffers{rows: map[string][]byte{}}
	start := func() *Service {
		return testService(t, Options{DB: db, Offers: offers, Now: func() time.Time { return time.Unix(clock.Load(), 0).UTC() }})
	}
	ctx := core.WithLiveApp(t.Context(), "plex")
	child := &core.User{ID: 7, MaxContentRating: "PG"}
	other := &core.User{ID: 8, MaxContentRating: "G"}
	adult := &core.User{ID: 9}
	// answers gives the first answer, before the check, and the one after it.
	answers := func(s *Service, u *core.User) [2]bool {
		t.Helper()
		s.ExpireAppAvailability()
		// Hold the worker so that the first answer comes before its check.
		hold := make(chan struct{})
		holdAppAvailability(s, hold)
		first, _ := s.AppAvailability(ctx, u)
		many := s.AppAvailabilityMany(ctx, []*core.User{u})[u.ID]
		close(hold)
		if many != first {
			t.Errorf("the users page says %v, the app %v", many, first)
		}
		if err := s.WaitForAppAvailability(ctx, u); err != nil {
			t.Fatal(err)
		}
		after, _ := s.AppAvailability(ctx, u)
		return [2]bool{first, after}
	}
	expect := func(what string, got, want [2]bool) {
		t.Helper()
		if got != want {
			t.Errorf("%s: before and after the check %v, want %v", what, got, want)
		}
	}

	s := start()
	channel, err := s.SaveChannel(ctx, Channel{ID: "news", Name: "News", Group: "News", Number: "1", Kind: "iptv", Enabled: true, GuideID: "news-guide", GuideSourceID: "guide", StreamURL: "https://example.invalid/news"})
	if err != nil {
		t.Fatal(err)
	}
	expect("a guide that names no ratings", answers(s, child), [2]bool{false, false})
	expect("a viewer without limits", answers(s, adult), [2]bool{true, true})

	insertRatedCatchUpProgramme(t, s, channel, "Family film", "PG", now.Add(-time.Hour), 2*time.Hour)
	insertRatedCatchUpProgramme(t, s, channel, "Late film", "R", now.Add(time.Hour), 6*time.Hour)
	expect("something allowed is on", answers(s, child), [2]bool{false, true})
	expect("a stricter limit", answers(s, other), [2]bool{false, false})

	pass(3 * time.Hour)
	expect("only the late film is on", answers(s, child), [2]bool{true, true})
	s.Close()
	s = start()
	expect("the same after a restart", answers(s, child), [2]bool{true, true})
	expect("never allowed, after a restart", answers(s, other), [2]bool{false, false})
	expect("a viewer without limits after a restart", answers(s, adult), [2]bool{true, true})

	rate := func(rating string) {
		t.Helper()
		channel.Rating = rating
		if channel, err = s.SaveChannel(ctx, channel); err != nil {
			t.Fatal(err)
		}
	}
	rate("R")
	expect("the owner rates the only channel above the limit", answers(s, child), [2]bool{true, false})
	rate("")
	expect("and takes the rating back", answers(s, child), [2]bool{false, true})

	stricter := *child
	stricter.MaxContentRating = "G"
	expect("the limit is lowered", answers(s, &stricter), [2]bool{false, false})

	pass(-3 * time.Hour)
	expect("the old limit again, something allowed is on", answers(s, child), [2]bool{true, true})
	pass(8 * 24 * time.Hour)
	expect("nothing allowed for longer than a guide", answers(s, child), [2]bool{true, false})
}

type ratedStartupCatalog struct{ *startupCatalog }

func (c ratedStartupCatalog) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	title, err := c.startupCatalog.Get(ctx, key)
	if title != nil {
		title.ContentRating = "PG"
	}
	return title, err
}

// Own channels are ready some seconds after a start. A child who may see them
// keeps Live TV until then, and gets their answer as soon as they are.
func TestLiveTVStaysOfferedWhileOwnChannelsGetReady(t *testing.T) {
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	offers := &memoryOffers{rows: map[string][]byte{}}
	ctx := core.WithLiveApp(t.Context(), "plex")
	child := &core.User{ID: 7, MaxContentRating: "PG", PlexRestricted: true}
	friend := &core.User{ID: 8, PlexRestricted: true}
	never := &core.User{ID: 9, MaxContentRating: "G", PlexRestricted: true}
	own := testChannel()
	own.Epoch = time.Now().Add(-time.Hour)
	own.Items = []Item{{Key: core.MovieKey(1), Title: "First", DurationMS: 12000, Rating: "PG"}}
	raw, err := json.Marshal(own)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO livetv_channels(id,data) VALUES(?,?)`, own.ID, string(raw)); err != nil {
		t.Fatal(err)
	}
	offered := func(s *Service, u *core.User) (bool, bool) {
		t.Helper()
		first, _ := s.AppAvailability(ctx, u)
		if err := s.WaitForAppAvailability(ctx, u); err != nil {
			t.Fatal(err)
		}
		after, _ := s.AppAvailability(ctx, u)
		return first, after
	}
	for _, start := range []struct {
		name  string
		child bool // the answer before the channel is ready
	}{{"first start", false}, {"restart", true}} {
		t.Run(start.name, func(t *testing.T) {
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			s, err := New(Options{DB: db, Offers: offers, Catalog: ratedStartupCatalog{&startupCatalog{gate: gate}}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			defer release()
			for _, tc := range []struct {
				u    *core.User
				want bool
			}{{child, start.child}, {friend, true}, {never, false}} {
				if first, after := offered(s, tc.u); first != tc.want || after != tc.want {
					t.Errorf("viewer %d while the channel gets ready: %v, then %v, want %v", tc.u.ID, first, after, tc.want)
				}
			}
			release()
			for s.appAvailability.guidesWarmed.Load() == 0 {
				time.Sleep(time.Millisecond)
			}
			for u, want := range map[*core.User]bool{child: true, friend: true, never: false} {
				if _, after := offered(s, u); after != want {
					t.Errorf("viewer %d once it is ready: %v, want %v", u.ID, after, want)
				}
			}
		})
	}
}
