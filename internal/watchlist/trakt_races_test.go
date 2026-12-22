package watchlist

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// liveTrakt is a Trakt account with a real list: writes change it, and an
// add past max is refused with HTTP 420.
type liveTrakt struct {
	mu     sync.Mutex
	list   []core.Title
	max    int
	refuse error // every write is refused
	writes []string
	// Called around every write, outside the lock, to hold a request or its
	// reply.
	onRequest, onReply func(key core.RatingKey, add bool)
	// onRead is called after the list was read and before it is returned.
	onRead func()
}

func (f *liveTrakt) Watchlist(context.Context, int64, int) ([]core.Title, error) {
	f.mu.Lock()
	titles, onRead := append([]core.Title{}, f.list...), f.onRead
	f.mu.Unlock()
	if onRead != nil {
		onRead()
	}
	return titles, nil
}

func (f *liveTrakt) SetWatchlist(_ context.Context, _ int64, title core.Title, add bool) (bool, error) {
	if f.onRequest != nil {
		f.onRequest(title.Key, add)
	}
	err := f.apply(title, add)
	if f.onReply != nil {
		f.onReply(title.Key, add)
	}
	return true, err
}

func (f *liveTrakt) apply(title core.Title, add bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, fmt.Sprintf("%d:%t", title.Key, add))
	if f.refuse != nil {
		return f.refuse
	}
	at := slices.IndexFunc(f.list, func(t core.Title) bool { return t.Key == title.Key })
	switch {
	case add && at < 0 && len(f.list) >= f.max:
		return traktFull
	case add && at < 0:
		f.list = append(f.list, title)
	case !add && at >= 0:
		f.list = slices.Delete(f.list, at, at+1)
	}
	return nil // a removal of a title not listed is accepted with zero deleted
}

func (f *liveTrakt) setRefuse(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse = err
}

func (f *liveTrakt) lists(key core.RatingKey) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.list, func(t core.Title) bool { return t.Key == key })
}

func (f *liveTrakt) sent(key core.RatingKey, add bool) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, w := range f.writes {
		if w == fmt.Sprintf("%d:%t", key, add) {
			n++
		}
	}
	return n
}

func liveMovie(id int64) core.Title {
	return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: fmt.Sprintf("Film %d", id),
		Released: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

// liveSetup serves films 10 to 19 from the catalogue and lists some of them
// on Trakt.
func liveSetup(t *testing.T, limit int, listed ...int64) (*Service, *liveTrakt) {
	t.Helper()
	s, _ := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	titles := map[core.RatingKey]core.Title{}
	for id := int64(10); id < 20; id++ {
		titles[core.MovieKey(id)] = liveMovie(id)
	}
	trakt := &liveTrakt{max: limit}
	for _, id := range listed {
		trakt.list = append(trakt.list, liveMovie(id))
	}
	s.o.Catalog, s.o.Trakt = fakeCatalog{titles: titles}, trakt
	return s, trakt
}

func mustMutate(t *testing.T, s *Service, id int64, add bool) MutationResult {
	t.Helper()
	result, err := s.Mutate(context.Background(), &core.User{ID: 1}, core.MovieKey(id), add, MembershipWrite)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func mustSync(t *testing.T, s *Service) {
	t.Helper()
	if err := s.Sync(context.Background(), &core.User{ID: 1}); err != nil {
		t.Fatal(err)
	}
}

func mustContain(t *testing.T, s *Service, id int64, want bool) {
	t.Helper()
	yes, err := s.Contains(context.Background(), 1, core.MovieKey(id))
	if err != nil || yes != want {
		t.Fatalf("film %d on the Ether watchlist = %t, %v; want %t", id, yes, err, want)
	}
}

func setPendingMax(t *testing.T, n int) {
	t.Helper()
	old := traktPendingMax
	traktPendingMax = n
	t.Cleanup(func() { traktPendingMax = old })
}

// snapshotTrakt answers imports from a function, with paging metadata.
type snapshotTrakt struct {
	*writableTrakt
	read func() core.WatchlistSnapshot
}

func (f snapshotTrakt) WatchlistSnapshot(context.Context, int64) (core.WatchlistSnapshot, error) {
	return f.read(), nil
}

// Import A reads a list without the title and stalls, import B applies one
// that still has it, then A resumes. A is out of date and must not drop the
// waiting removal, or the next import brings the title back.
func TestTraktOutdatedImportKeepsAWaitingRemoval(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	mustSync(t, s)
	trakt.set(errors.New("trakt watchlist: HTTP 503"), nil)
	if result := mustMutate(t, s, 11, false); !result.TraktPending {
		t.Fatal("the removal does not wait")
	}
	u := &core.User{ID: 1}
	reading, resume, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- s.syncSource(context.Background(), u, "trakt", snapshotTrakt{trakt, func() core.WatchlistSnapshot {
			close(reading)
			<-resume
			return core.WatchlistSnapshot{Complete: true}
		}})
	}()
	<-reading
	errB := s.syncSource(context.Background(), u, "trakt", trakt)
	close(resume)
	if err := errors.Join(errB, <-done); err != nil {
		t.Fatal(err)
	}
	if n := pendingTraktWrites(t, s, 1); n != 1 {
		t.Fatalf("waiting removals after the outdated import = %d, want 1", n)
	}
	mustSync(t, s)
	mustContain(t, s, 11, false)
}

// Trakt can list a film with an IMDb ID and no TMDB ID. A waiting removal is
// settled only when no such entry can be its title.
func TestTraktEntryWithoutTMDBKeepsARemovalWaiting(t *testing.T) {
	entry := func(typ core.MediaType, ids core.IDs) core.Title { return core.Title{Type: typ, IDs: ids} }
	for _, tc := range []struct {
		name  string
		ids   core.IDs
		entry core.Title
		want  int
	}{
		{"same film", core.IDs{IMDB: "tt11"}, entry(core.TypeMovie, core.IDs{IMDB: "tt11"}), 1},
		{"cannot tell", core.IDs{}, entry(core.TypeMovie, core.IDs{IMDB: "tt11"}), 1},
		{"another film", core.IDs{IMDB: "tt11"}, entry(core.TypeMovie, core.IDs{IMDB: "tt99"}), 0},
		{"a series", core.IDs{}, entry(core.TypeShow, core.IDs{IMDB: "tt11"}), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
			film := liveMovie(11)
			film.IDs = tc.ids
			trakt.setTitles(film)
			mustSync(t, s)
			trakt.set(errors.New("trakt watchlist: HTTP 503"), nil)
			mustMutate(t, s, 11, false)
			err := s.syncSource(context.Background(), &core.User{ID: 1}, "trakt", snapshotTrakt{trakt, func() core.WatchlistSnapshot {
				return core.WatchlistSnapshot{Observed: 1, Complete: true, Unidentified: []core.Title{tc.entry}}
			}})
			if err != nil {
				t.Fatal(err)
			}
			if n := pendingTraktWrites(t, s, 1); n != tc.want {
				t.Fatalf("waiting removals = %d, want %d", n, tc.want)
			}
		})
	}
}

// A removal Trakt accepts with zero titles deleted clears the full mark but
// frees no room. An add made before the first waiting one is refused again
// meets HTTP 420 too, and must not grow the queue past its bound.
func TestTraktEmptyRemovalKeepsTheWaitingBound(t *testing.T) {
	setPendingMax(t, 1)
	s, trakt := liveSetup(t, 1, 11)
	mustSync(t, s)
	mustMutate(t, s, 10, true)
	if !mustStatus(t, s, 1).Full || pendingTraktWrites(t, s, 1) != 1 {
		t.Fatal("the waiting adds are not at their bound")
	}
	// The viewer replaced 11 with 12 on Trakt: the list is still full.
	trakt.mu.Lock()
	trakt.list = []core.Title{liveMovie(12)}
	trakt.mu.Unlock()
	retrying, resume := make(chan struct{}), make(chan struct{})
	trakt.onRequest = func(key core.RatingKey, add bool) {
		if key == core.MovieKey(10) && add {
			close(retrying)
			<-resume
		}
	}
	mustMutate(t, s, 11, false)
	<-retrying
	result := mustMutate(t, s, 13, true)
	close(resume)
	s.traktFlushes.Wait()
	if n := pendingTraktWrites(t, s, 1); n != 1 {
		t.Fatalf("waiting adds = %d, want the bound of 1", n)
	}
	if !result.Saved || result.TraktPending || !mustStatus(t, s, 1).Full {
		t.Fatalf("add past the bound = %+v, status %+v", result, mustStatus(t, s, 1))
	}
	mustContain(t, s, 13, true)
}

// waitingRemovals imports n+1 films, marks the list full and leaves the
// removals of the last n waiting.
func waitingRemovals(t *testing.T, n int) (*Service, *writableTrakt) {
	t.Helper()
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	var titles []core.Title
	for i := range n + 1 {
		titles = append(titles, liveMovie(int64(100+i)))
	}
	trakt.setTitles(titles...)
	mustSync(t, s)
	trakt.set(traktFull, nil)
	for i := range n {
		mustMutate(t, s, int64(101+i), false)
	}
	if got := pendingTraktWrites(t, s, 1); got != n || !mustStatus(t, s, 1).Full {
		t.Fatalf("waiting = %d, want %d on a full list", got, n)
	}
	trakt.set(nil, nil)
	return s, trakt
}

// hookedTrakt runs a hook before every write; an error is Trakt's answer.
type hookedTrakt struct {
	*writableTrakt
	before func(key core.RatingKey) error
}

func (f hookedTrakt) SetWatchlist(ctx context.Context, userID int64, title core.Title, add bool) (bool, error) {
	if err := f.before(title.Key); err != nil {
		return true, err
	}
	return f.writableTrakt.SetWatchlist(ctx, userID, title, add)
}

// One HTTP 503 in the first batch does not hold back the next one: every
// waiting change is sent once, and the failed one waits for the next sync.
func TestTraktTemporaryFailureDoesNotStrandTheNextBatch(t *testing.T) {
	s, trakt := waitingRemovals(t, 101)
	calls := map[core.RatingKey]int{}
	s.o.Trakt = hookedTrakt{trakt, func(key core.RatingKey) error {
		calls[key]++
		if len(calls) == 2 { // the first waiting change
			return errors.New("trakt watchlist: HTTP 503")
		}
		return nil
	}}
	mustMutate(t, s, 100, false)
	s.traktFlushes.Wait()
	if n, sent := pendingTraktWrites(t, s, 1), len(trakt.written()); n != 1 || sent != 101 {
		t.Fatalf("after the flush: %d waiting, %d sent; want 1 and 101", n, sent)
	}
	for key, n := range calls {
		if n != 1 {
			t.Fatalf("%d was sent %d times", key, n)
		}
	}
}

// Turning Trakt watchlists off while a waiting change is being sent lets
// that write finish and starts no other.
func TestTraktSwitchedOffDuringAFlushStopsIt(t *testing.T) {
	s, trakt := waitingRemovals(t, 5)
	sending, resume := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	calls := 0
	s.o.Trakt = hookedTrakt{trakt, func(core.RatingKey) error {
		mu.Lock()
		calls++
		first := calls == 2 // after the removal that clears the mark
		mu.Unlock()
		if first {
			close(sending)
			<-resume
		}
		return nil
	}}
	mustMutate(t, s, 100, false)
	<-sending
	err := s.SaveSettings(context.Background(), Settings{Enabled: true, Trakt: false, CheckHours: 6})
	close(resume)
	if err != nil {
		t.Fatal(err)
	}
	s.traktFlushes.Wait()
	if n, sent := pendingTraktWrites(t, s, 1), len(trakt.written()); n != 4 || sent != 2 {
		t.Fatalf("after the switch: %d waiting, %d sent; want 4 and 2", n, sent)
	}
}

// Trakt accepts a film that takes the last slot, the next add is refused at
// the limit, and the viewer removes the first film before any import has
// listed it. The removal must reach Trakt whether or not the reply to the
// add has arrived.
func TestTraktRemovalOfAnAddNoImportListed(t *testing.T) {
	t.Run("reply delivered", func(t *testing.T) {
		s, trakt := liveSetup(t, 1)
		mustMutate(t, s, 10, true)
		mustMutate(t, s, 13, true)
		if !mustStatus(t, s, 1).Full {
			t.Fatal("not marked full")
		}
		mustMutate(t, s, 10, false)
		checkRemovalReachedTrakt(t, s, trakt)
	})
	t.Run("reply on its way", func(t *testing.T) {
		s, trakt := liveSetup(t, 1)
		accepted, reply, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		trakt.onReply = func(key core.RatingKey, add bool) {
			if key == core.MovieKey(10) && add {
				close(accepted)
				<-reply
			}
		}
		go func() {
			_, err := s.Mutate(context.Background(), &core.User{ID: 1}, core.MovieKey(10), true, MembershipWrite)
			done <- err
		}()
		<-accepted
		mustMutate(t, s, 13, true)
		full := mustStatus(t, s, 1).Full
		mustMutate(t, s, 10, false)
		close(reply)
		if err := <-done; err != nil || !full {
			t.Fatalf("full = %t, %v", full, err)
		}
		checkRemovalReachedTrakt(t, s, trakt)
	})
	// An import that read the list before Trakt accepted the film, and
	// applies after, knows nothing about it.
	t.Run("import read before", func(t *testing.T) {
		s, trakt := liveSetup(t, 1)
		read, resume, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		trakt.onRead = func() {
			close(read)
			<-resume
		}
		go func() { done <- s.syncSource(context.Background(), &core.User{ID: 1}, "trakt", trakt) }()
		<-read
		trakt.mu.Lock()
		trakt.onRead = nil
		trakt.mu.Unlock()
		mustMutate(t, s, 10, true)
		close(resume)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		mustMutate(t, s, 13, true)
		mustMutate(t, s, 10, false)
		checkRemovalReachedTrakt(t, s, trakt)
	})
}

// checkRemovalReachedTrakt checks that film 10 left Trakt before any sync,
// that the add of 13 took its slot, and that the next import agrees.
func checkRemovalReachedTrakt(t *testing.T, s *Service, trakt *liveTrakt) {
	t.Helper()
	s.traktFlushes.Wait()
	if trakt.lists(core.MovieKey(10)) || !trakt.lists(core.MovieKey(13)) {
		t.Fatalf("on Trakt: 10=%t 13=%t; writes %v", trakt.lists(core.MovieKey(10)), trakt.lists(core.MovieKey(13)), trakt.writes)
	}
	mustSync(t, s)
	mustContain(t, s, 10, false)
	mustContain(t, s, 13, true)
	if n := pendingTraktWrites(t, s, 1); n != 0 {
		t.Fatalf("%d changes still waiting", n)
	}
}

// An imported film is removed, added again and removed again while the list
// is full. The first removal deleted its imported membership and the re-add
// replaced the waiting removal, with or without a free slot for the add. The
// second removal must still reach Trakt.
func TestTraktSecondRemovalOfAnImportedTitle(t *testing.T) {
	for _, slots := range []int{1, 2} {
		t.Run(fmt.Sprintf("slots=%d", slots), func(t *testing.T) {
			setPendingMax(t, slots)
			s, trakt := liveSetup(t, 1, 11)
			mustSync(t, s)
			mustMutate(t, s, 10, true) // refused at the limit, waits
			trakt.setRefuse(traktFull)
			mustMutate(t, s, 11, false)
			mustMutate(t, s, 11, true)
			sent := trakt.sent(core.MovieKey(11), false)
			mustMutate(t, s, 11, false)
			if got := trakt.sent(core.MovieKey(11), false) - sent; got != 1 {
				t.Fatalf("the second removal was sent %d times, want 1", got)
			}
			mustSync(t, s)
			mustContain(t, s, 11, false)
			// Trakt takes the next removal of the title: it leaves the list.
			trakt.setRefuse(nil)
			mustMutate(t, s, 11, false)
			s.traktFlushes.Wait()
			mustSync(t, s)
			mustContain(t, s, 11, false)
			if trakt.lists(core.MovieKey(11)) || !trakt.lists(core.MovieKey(10)) {
				t.Fatalf("on Trakt: 11=%t 10=%t", trakt.lists(core.MovieKey(11)), trakt.lists(core.MovieKey(10)))
			}
		})
	}
}

// A change made while Trakt watchlists are off for the household replaces the
// one already waiting for the same title, so the outdated one is not sent
// once they are on again. A title with nothing waiting stays in Ether only.
func TestTraktChangeWhileSwitchedOffReplacesTheWaitingOne(t *testing.T) {
	for _, tc := range []struct {
		name   string
		listed []int64
		refuse error
		add    bool // the change that waits; the opposite one follows
	}{
		{"add then remove", nil, errors.New("trakt down"), true},
		{"remove then add", []int64{10}, errors.New("trakt down"), false},
		{"add then remove, list full", nil, traktFull, true},
		{"remove then add, list full", []int64{10}, traktFull, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, trakt := liveSetup(t, 5, tc.listed...)
			toggle := func(on bool) {
				t.Helper()
				if err := s.SaveSettings(context.Background(), Settings{Enabled: true, Trakt: on, CheckHours: 6}); err != nil {
					t.Fatal(err)
				}
			}
			mustSync(t, s)
			trakt.setRefuse(tc.refuse)
			mustMutate(t, s, 10, tc.add)
			if n := pendingTraktWrites(t, s, 1); n != 1 {
				t.Fatalf("%d changes waiting, want 1", n)
			}
			toggle(false)
			outdated, all := trakt.sent(core.MovieKey(10), tc.add), len(trakt.writes)
			mustMutate(t, s, 10, !tc.add)
			mustMutate(t, s, 12, true)
			if n := len(trakt.writes) - all; n != 0 {
				t.Fatalf("%d writes sent while switched off", n)
			}
			trakt.setRefuse(nil)
			toggle(true)
			mustMutate(t, s, 13, true) // clears a full mark
			s.traktFlushes.Wait()
			mustSync(t, s)
			if n := trakt.sent(core.MovieKey(10), tc.add) - outdated; n != 0 {
				t.Errorf("the outdated change was sent %d times", n)
			}
			mustContain(t, s, 10, !tc.add)
			if trakt.lists(core.MovieKey(10)) == tc.add {
				t.Errorf("film 10 on Trakt = %t, want %t", tc.add, !tc.add)
			}
			if trakt.lists(core.MovieKey(12)) {
				t.Error("an add made while switched off was sent")
			}
			if n := pendingTraktWrites(t, s, 1); n != 0 {
				t.Errorf("%d changes still waiting", n)
			}
		})
	}
}
