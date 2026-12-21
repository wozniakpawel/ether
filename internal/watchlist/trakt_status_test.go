package watchlist

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// writableTrakt is a linked Trakt account: it serves a watchlist and records
// every write Ether sends to it.
type writableTrakt struct {
	mu       sync.Mutex
	titles   []core.Title
	writes   []string
	attempts int
	fail     error // every write fails
	failAdds error // only adds fail
}

func (f *writableTrakt) Watchlist(context.Context, int64, int) ([]core.Title, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]core.Title(nil), f.titles...), nil
}

func (f *writableTrakt) SetWatchlist(_ context.Context, userID int64, title core.Title, add bool) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	if f.fail != nil {
		return true, f.fail
	}
	if add && f.failAdds != nil {
		return true, f.failAdds
	}
	f.writes = append(f.writes, fmt.Sprintf("%d:%d:%t", userID, title.Key, add))
	return true, nil
}

func (f *writableTrakt) written() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...)
}

func (f *writableTrakt) set(fail, failAdds error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail, f.failAdds = fail, failAdds
}

func (f *writableTrakt) setTitles(titles ...core.Title) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.titles = titles
}

func (f *writableTrakt) tries() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts
}

func traktSyncSetup(t *testing.T, cfg Settings) (*Service, *writableTrakt) {
	t.Helper()
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	movie := core.Title{Key: core.MovieKey(10), Type: core.TypeMovie, Title: "Local", Released: now.Add(-time.Hour)}
	fromTrakt := core.Title{Key: core.MovieKey(11), Type: core.TypeMovie, Title: "From Trakt", Released: now.Add(-time.Hour)}
	trakt := &writableTrakt{titles: []core.Title{fromTrakt}}
	s := New(db, Options{
		Catalog: fakeCatalog{titles: map[core.RatingKey]core.Title{movie.Key: movie, fromTrakt.Key: fromTrakt}},
		Trakt:   trakt,
		Now:     func() time.Time { return now },
	})
	t.Cleanup(s.traktFlushes.Wait)
	if err := s.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	return s, trakt
}

func pendingTraktWrites(t *testing.T, s *Service, uid int64) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM watchlist_trakt_writes WHERE user_id=?`, uid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func mustStatus(t *testing.T, s *Service, uid int64) traktStatus {
	t.Helper()
	st, err := s.traktStatus(context.Background(), uid)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// importOnlyTitle12 makes title 12 the only title on the viewer's Trakt
// watchlist and imports it, so removing it is sent even while full.
func importOnlyTitle12(t *testing.T, s *Service, trakt *writableTrakt, u *core.User) {
	t.Helper()
	trakt.setTitles(core.Title{Key: core.MovieKey(12), Type: core.TypeMovie, Title: "On Trakt", Released: s.o.Now().Add(-time.Hour)})
	if err := s.Sync(context.Background(), u); err != nil {
		t.Fatal(err)
	}
}

// traktFull is how the Trakt client reports HTTP 420.
var traktFull = fmt.Errorf("%w (HTTP 420)", core.ErrTraktWatchlistFull)

func TestTraktWritesAndImportWhileTraktWatchlistsOn(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	u := &core.User{ID: 1}
	if _, err := s.Mutate(ctx, u, core.MovieKey(10), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mutate(ctx, u, core.MovieKey(10), false, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	if got := trakt.written(); len(got) != 2 || got[0] != fmt.Sprintf("1:%d:true", core.MovieKey(10)) || got[1] != fmt.Sprintf("1:%d:false", core.MovieKey(10)) {
		t.Fatalf("writes = %v", got)
	}
	if err := s.Sync(ctx, u); err != nil {
		t.Fatal(err)
	}
	if yes, _ := s.Contains(ctx, u.ID, core.MovieKey(11)); !yes {
		t.Fatal("the Trakt watchlist was not imported")
	}
}

func TestTraktSourceSwitchOffStopsWrites(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	u := &core.User{ID: 1}
	// A write left waiting while Trakt watchlists were on.
	trakt.set(errors.New("trakt watchlist: HTTP 503"), nil)
	if _, err := s.Mutate(ctx, u, core.MovieKey(10), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	trakt.set(nil, nil)
	if err := s.SaveSettings(ctx, Settings{Enabled: true, Trakt: false, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	tries := trakt.tries()
	if _, err := s.Mutate(ctx, u, core.MovieKey(11), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(ctx, u); err != nil {
		t.Fatal(err)
	}
	if trakt.tries() != tries || len(trakt.written()) != 0 {
		t.Fatalf("Trakt watchlists off still wrote: %d tries, %v", trakt.tries()-tries, trakt.written())
	}
	if yes, _ := s.Contains(ctx, u.ID, core.MovieKey(11)); !yes {
		t.Fatal("the local add was lost")
	}
}

func TestTraktWriteFailureIsRetriedAndVisible(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	u := &core.User{ID: 1}
	trakt.set(errors.New("trakt watchlist: HTTP 503"), nil)
	result, err := s.Mutate(ctx, u, core.MovieKey(10), true, MembershipWrite)
	if err != nil || !result.Saved || !result.TraktPending {
		t.Fatalf("failed write = %+v, %v", result, err)
	}
	if yes, _ := s.Contains(ctx, u.ID, core.MovieKey(10)); !yes {
		t.Fatal("a Trakt failure lost the local add")
	}
	st := mustStatus(t, s, u.ID)
	if st.Full || st.WriteError == "" || st.WriteErrorAt.IsZero() || pendingTraktWrites(t, s, u.ID) != 1 {
		t.Fatalf("status after failure = %+v, pending %d", st, pendingTraktWrites(t, s, u.ID))
	}
	// The next sync tries again; a success clears the failure.
	trakt.set(nil, nil)
	if err := s.Sync(ctx, u); err != nil {
		t.Fatal(err)
	}
	if got := trakt.written(); len(got) != 1 || pendingTraktWrites(t, s, u.ID) != 0 {
		t.Fatalf("retry writes = %v, pending %d", got, pendingTraktWrites(t, s, u.ID))
	}
	if st := mustStatus(t, s, u.ID); st.WriteError != "" || st.Full {
		t.Fatalf("success did not clear the failure: %+v", st)
	}
}

func TestTraktAccountLimitKeepsChangesInEther(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	u, other := &core.User{ID: 1}, &core.User{ID: 2}

	// An add left waiting by an ordinary failure ...
	trakt.set(errors.New("trakt watchlist: HTTP 503"), nil)
	if _, err := s.Mutate(ctx, u, core.MovieKey(11), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	// ... and a refusal at the account limit.
	trakt.set(nil, traktFull)
	result, err := s.Mutate(ctx, u, core.MovieKey(10), true, MembershipWrite)
	if err != nil || !result.Saved || !result.TraktPending {
		t.Fatalf("add at the limit = %+v, %v", result, err)
	}
	if yes, _ := s.Contains(ctx, u.ID, core.MovieKey(10)); !yes {
		t.Fatal("the add was not kept in Ether")
	}
	st := mustStatus(t, s, u.ID)
	if !st.Full || !strings.Contains(st.WriteError, "limit") {
		t.Fatalf("status at the limit = %+v", st)
	}
	// Both adds wait for Trakt: none is dropped.
	if n := pendingTraktWrites(t, s, u.ID); n != 2 {
		t.Fatalf("waiting at the limit = %d, want both adds", n)
	}

	// While full, each new change is tried once and waits, and nothing is
	// retried. Removing a title whose add waits cancels that add: there is
	// nothing to remove on Trakt.
	tries := trakt.tries()
	trakt.set(traktFull, nil)
	if result, err = s.Mutate(ctx, u, core.MovieKey(10), false, MembershipWrite); err != nil || result.TraktPending {
		t.Fatalf("removal at the limit = %+v, %v", result, err)
	}
	if result, err = s.Mutate(ctx, u, core.MovieKey(11), true, MembershipWrite); err != nil || !result.TraktPending {
		t.Fatalf("add at the limit = %+v, %v", result, err)
	}
	if trakt.tries() != tries+1 {
		t.Fatalf("the add was not tried once: %d tries", trakt.tries()-tries)
	}
	if n := pendingTraktWrites(t, s, u.ID); n != 1 {
		t.Fatalf("waiting at the limit = %d, want the add", n)
	}
	// Trakt already lists the waiting add (11): the import settles it.
	for range 3 {
		if err := s.Sync(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if trakt.tries() != tries+1 || pendingTraktWrites(t, s, u.ID) != 0 {
		t.Fatalf("retried while full: %d tries, %d waiting", trakt.tries()-tries, pendingTraktWrites(t, s, u.ID))
	}
	if !mustStatus(t, s, u.ID).Full {
		t.Fatal("a failure while full cleared the mark")
	}

	// Another viewer is not affected.
	trakt.set(nil, nil)
	if _, err := s.Mutate(ctx, other, core.MovieKey(10), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	s.traktFlushes.Wait()
	if !mustStatus(t, s, u.ID).Full || mustStatus(t, s, other.ID).Full || pendingTraktWrites(t, s, u.ID) != 0 {
		t.Fatal("the mark or its flush leaked between viewers")
	}
	// Queuing for the other viewer is as usual: an ordinary failure waits
	// and is retried.
	trakt.set(errors.New("trakt watchlist: HTTP 503"), nil)
	if result, err = s.Mutate(ctx, other, core.MovieKey(11), true, MembershipWrite); err != nil || !result.TraktPending {
		t.Fatalf("other viewer's failed add = %+v, %v", result, err)
	}
}

// The three checks of the pull request's review: writes resume on their own
// after the first success, with no restart or setting; a change made while
// the list was full is sent then, not dropped; and the full message clears
// as soon as a write succeeds.
func TestTraktFullListResumesAndSendsWaitingChanges(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	u := &core.User{ID: 1}
	clock := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	s.o.Now = func() time.Time { return clock }
	tick := func() { clock = clock.Add(time.Minute) }
	importOnlyTitle12(t, s, trakt, u)

	// The list is full: Trakt refuses adds, takes removals.
	trakt.set(nil, traktFull)
	if _, err := s.Mutate(ctx, u, core.MovieKey(11), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	tick()
	if _, err := s.Mutate(ctx, u, core.MovieKey(10), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	if st := mustStatus(t, s, u.ID); !st.Full {
		t.Fatalf("not marked full: %+v", st)
	}
	if n := pendingTraktWrites(t, s, u.ID); n != 2 {
		t.Fatalf("waiting while full = %d, want both adds", n)
	}

	// Trakt has room again (the viewer upgraded or made room on Trakt).
	// Nothing is retried on its own while marked, but the next change the
	// viewer makes is sent; Trakt takes it.
	trakt.set(nil, nil)
	tick()
	result, err := s.Mutate(ctx, u, core.MovieKey(12), false, MembershipWrite)
	if err != nil || result.TraktPending {
		t.Fatalf("removal after Trakt made room = %+v, %v", result, err)
	}
	// Check 3: the full message clears with that write.
	if st := mustStatus(t, s, u.ID); st.Full || st.WriteError != "" {
		t.Fatalf("a successful write left the status %+v", st)
	}
	// Check 2: the adds made while full are sent then, in the order they
	// were made.
	s.traktFlushes.Wait()
	want := []string{
		fmt.Sprintf("1:%d:false", core.MovieKey(12)),
		fmt.Sprintf("1:%d:true", core.MovieKey(11)),
		fmt.Sprintf("1:%d:true", core.MovieKey(10)),
	}
	if got := trakt.written(); !slices.Equal(got, want) {
		t.Fatalf("writes after the mark cleared = %v, want %v", got, want)
	}
	if n := pendingTraktWrites(t, s, u.ID); n != 0 {
		t.Fatalf("still waiting after the flush = %d", n)
	}
	// Check 1: writes are back to normal with no restart or setting: a new
	// add is sent at once, and an ordinary failure is retried on the next
	// sync.
	tick()
	if result, err := s.Mutate(ctx, u, core.MovieKey(10), false, MembershipWrite); err != nil || result.TraktPending {
		t.Fatalf("removal after the mark cleared = %+v, %v", result, err)
	}
	trakt.set(errors.New("trakt watchlist: HTTP 503"), nil)
	tick()
	if result, err := s.Mutate(ctx, u, core.MovieKey(10), true, MembershipWrite); err != nil || !result.TraktPending {
		t.Fatalf("failed add after the mark cleared = %+v, %v", result, err)
	}
	trakt.set(nil, nil)
	tick()
	if err := s.Sync(ctx, u); err != nil {
		t.Fatal(err)
	}
	if got := trakt.written(); got[len(got)-1] != fmt.Sprintf("1:%d:true", core.MovieKey(10)) || pendingTraktWrites(t, s, u.ID) != 0 {
		t.Fatalf("retry after the mark cleared: writes %v, waiting %d", got, pendingTraktWrites(t, s, u.ID))
	}
}

// A waiting add that meets the limit again sets the mark again; it and the
// changes after it keep waiting.
func TestTraktFlushStopsWhenTheListIsFullAgain(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	u := &core.User{ID: 1}
	clock := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	s.o.Now = func() time.Time { return clock }
	importOnlyTitle12(t, s, trakt, u)
	trakt.set(nil, traktFull)
	for _, key := range []core.RatingKey{core.MovieKey(11), core.MovieKey(10)} {
		if _, err := s.Mutate(ctx, u, key, true, MembershipWrite); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(time.Minute)
	}
	tries := trakt.tries()
	// A removal succeeds and clears the mark; the first waiting add is
	// refused again.
	if _, err := s.Mutate(ctx, u, core.MovieKey(12), false, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	s.traktFlushes.Wait()
	if got := trakt.tries() - tries; got != 2 {
		t.Fatalf("tries = %d, want the removal and one waiting add", got)
	}
	if !mustStatus(t, s, u.ID).Full || pendingTraktWrites(t, s, u.ID) != 2 {
		t.Fatalf("after a refused flush: status %+v, waiting %d", mustStatus(t, s, u.ID), pendingTraktWrites(t, s, u.ID))
	}
}

// While full, at most traktPendingMax adds wait; a change to a title
// that already waits replaces it.
func TestTraktWaitingChangesAreBounded(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	u := &core.User{ID: 1}
	defer func(n int) { traktPendingMax = n }(traktPendingMax)
	traktPendingMax = 1
	trakt.set(nil, traktFull)
	if _, err := s.Mutate(ctx, u, core.MovieKey(10), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	tries := trakt.tries()
	if result, err := s.Mutate(ctx, u, core.MovieKey(11), true, MembershipWrite); err != nil || !result.Saved || result.TraktPending {
		t.Fatalf("add past the bound = %+v, %v", result, err)
	}
	if trakt.tries() != tries || pendingTraktWrites(t, s, u.ID) != 1 {
		t.Fatalf("add past the bound: %d tries, %d waiting", trakt.tries()-tries, pendingTraktWrites(t, s, u.ID))
	}
	if yes, _ := s.Contains(ctx, u.ID, core.MovieKey(11)); !yes {
		t.Fatal("the add past the bound was not kept in Ether")
	}
	// Removing the waiting title cancels its add.
	trakt.set(traktFull, nil)
	if _, err := s.Mutate(ctx, u, core.MovieKey(10), false, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	if n := pendingTraktWrites(t, s, u.ID); n != 0 {
		t.Fatalf("waiting after the removal = %d", n)
	}
}

// A removal of a title that is on Trakt can only free room, so it is sent
// even when traktPendingMax changes already wait. One that Trakt takes
// clears the mark and the waiting changes go out; one that fails waits past
// the bound, so the next import does not bring the title back.
func TestTraktRemovalPastTheWaitingBound(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused=%t", refused), func(t *testing.T) {
			s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
			ctx := context.Background()
			u := &core.User{ID: 1}
			defer func(n int) { traktPendingMax = n }(traktPendingMax)
			traktPendingMax = 1
			// Title 11 is on the viewer's Trakt watchlist.
			if err := s.Sync(ctx, u); err != nil {
				t.Fatal(err)
			}
			// The list is full and an add fills the waiting changes.
			trakt.set(nil, traktFull)
			if _, err := s.Mutate(ctx, u, core.MovieKey(10), true, MembershipWrite); err != nil {
				t.Fatal(err)
			}
			if !mustStatus(t, s, u.ID).Full || pendingTraktWrites(t, s, u.ID) != 1 {
				t.Fatal("the waiting changes are not full")
			}
			// The removal frees a slot on Trakt, or Trakt refuses it too.
			if refused {
				trakt.set(traktFull, nil)
			} else {
				trakt.set(nil, nil)
			}
			tries := trakt.tries()
			result, err := s.Mutate(ctx, u, core.MovieKey(11), false, MembershipWrite)
			if err != nil || result.TraktPending != refused {
				t.Fatalf("removal past the bound = %+v, %v", result, err)
			}
			// A removal Trakt takes also sends the waiting add.
			s.traktFlushes.Wait()
			if want := map[bool]int{false: 2, true: 1}[refused]; trakt.tries()-tries != want {
				t.Fatalf("tries = %d, want %d", trakt.tries()-tries, want)
			}
			if !refused {
				want := []string{fmt.Sprintf("1:%d:false", core.MovieKey(11)), fmt.Sprintf("1:%d:true", core.MovieKey(10))}
				if got := trakt.written(); !slices.Equal(got, want) {
					t.Fatalf("writes = %v, want %v", got, want)
				}
				if st := mustStatus(t, s, u.ID); st.Full || st.WriteError != "" || pendingTraktWrites(t, s, u.ID) != 0 {
					t.Fatalf("after the removal: status %+v, waiting %d", st, pendingTraktWrites(t, s, u.ID))
				}
				return
			}
			if !mustStatus(t, s, u.ID).Full || pendingTraktWrites(t, s, u.ID) != 2 {
				t.Fatalf("refused removal: status %+v, waiting %d", mustStatus(t, s, u.ID), pendingTraktWrites(t, s, u.ID))
			}
			if err := s.Sync(ctx, u); err != nil {
				t.Fatal(err)
			}
			if yes, _ := s.Contains(ctx, u.ID, core.MovieKey(11)); yes {
				t.Fatal("the import brought back a title whose removal Trakt refused")
			}
		})
	}
}

// Re-adding a title whose removal waits cancels that removal. With no free
// slot the title stays as it is on Trakt and nothing new waits, so one
// title never takes a second add past the bound.
func TestTraktReAddingAWaitingRemovalKeepsTheBound(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	u := &core.User{ID: 1}
	defer func(n int) { traktPendingMax = n }(traktPendingMax)
	traktPendingMax = 1
	if err := s.Sync(ctx, u); err != nil {
		t.Fatal(err)
	}
	// Add A (10) fills the slot; Trakt refuses the removal of B (11).
	trakt.set(nil, traktFull)
	if _, err := s.Mutate(ctx, u, core.MovieKey(10), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	trakt.set(traktFull, nil)
	if result, err := s.Mutate(ctx, u, core.MovieKey(11), false, MembershipWrite); err != nil || !result.TraktPending {
		t.Fatalf("refused removal = %+v, %v", result, err)
	}
	// The viewer changes their mind.
	tries := trakt.tries()
	result, err := s.Mutate(ctx, u, core.MovieKey(11), true, MembershipWrite)
	if err != nil || !result.Saved || result.TraktPending || trakt.tries() != tries {
		t.Fatalf("re-add = %+v, %v, %d tries", result, err, trakt.tries()-tries)
	}
	var adds, removals int
	if err := s.db.QueryRow(`SELECT COUNT(CASE WHEN add_title=1 THEN 1 END),COUNT(CASE WHEN add_title=0 THEN 1 END)
		FROM watchlist_trakt_writes WHERE user_id=1`).Scan(&adds, &removals); err != nil || adds != 1 || removals != 0 {
		t.Fatalf("waiting after the re-add: %d adds, %d removals, %v", adds, removals, err)
	}
	// B is still on Trakt, so the next import keeps it.
	if err := s.Sync(ctx, u); err != nil {
		t.Fatal(err)
	}
	if yes, _ := s.Contains(ctx, u.ID, core.MovieKey(11)); !yes {
		t.Fatal("the re-added title is gone after the import")
	}
}

// Only waiting adds take slots: a refused removal of a title on Trakt does
// not block a new add once the owner feed's waiting add has dropped out.
func TestTraktWaitingRemovalDoesNotTakeAnAddSlot(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	u := &core.User{ID: 1}
	defer func(n int) { traktPendingMax = n }(traktPendingMax)
	traktPendingMax = 1
	if err := s.Sync(ctx, u); err != nil {
		t.Fatal(err)
	}
	trakt.set(traktFull, traktFull)
	feed := core.Title{Key: core.MovieKey(12), Type: core.TypeMovie, Title: "From the feed"}
	if _, err := s.applyOwnerFeedSnapshot(ctx, sourcePlexOwnerRSS, u, core.WatchlistSnapshot{Titles: []core.Title{feed}, Complete: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mutate(ctx, u, core.MovieKey(11), false, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	if n := pendingTraktWrites(t, s, u.ID); n != 2 {
		t.Fatalf("waiting = %d, want the feed add and the removal", n)
	}
	// A drops out of the owner feed.
	if _, err := s.applyOwnerFeedSnapshot(ctx, sourcePlexOwnerRSS, u, core.WatchlistSnapshot{Complete: true}); err != nil {
		t.Fatal(err)
	}
	tries := trakt.tries()
	result, err := s.Mutate(ctx, u, core.MovieKey(10), true, MembershipWrite)
	if err != nil || !result.TraktPending || trakt.tries() != tries+1 || pendingTraktWrites(t, s, u.ID) != 2 {
		t.Fatalf("new add = %+v, %v, %d tries, %d waiting", result, err, trakt.tries()-tries, pendingTraktWrites(t, s, u.ID))
	}
}

// A complete import drops a waiting removal of a title no longer on Trakt
// and a waiting add of a title now on it, so replacing titles on Trakt
// does not grow the queue.
func TestTraktImportDropsObsoleteWaitingChanges(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	u := &core.User{ID: 1}
	defer func(n int) { traktPendingMax = n }(traktPendingMax)
	traktPendingMax = 1
	if err := s.Sync(ctx, u); err != nil {
		t.Fatal(err)
	}
	trakt.set(traktFull, traktFull)
	if _, err := s.Mutate(ctx, u, core.MovieKey(10), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	gone := core.MovieKey(11)
	for i := range 3 {
		// Trakt refuses the removal; the viewer then replaces the title on
		// Trakt, and also adds the title waiting in Ether there.
		if _, err := s.Mutate(ctx, u, gone, false, MembershipWrite); err != nil {
			t.Fatal(err)
		}
		next := core.Title{Key: core.MovieKey(int64(20 + i)), Type: core.TypeMovie, Title: "Replacement", Released: s.o.Now().Add(-time.Hour)}
		local := core.Title{Key: core.MovieKey(10), Type: core.TypeMovie, Title: "Local", Released: s.o.Now().Add(-time.Hour)}
		trakt.setTitles(next, local)
		if err := s.Sync(ctx, u); err != nil {
			t.Fatal(err)
		}
		if n := pendingTraktWrites(t, s, u.ID); n != 0 {
			t.Fatalf("round %d: %d changes still waiting", i, n)
		}
		if yes, _ := s.Contains(ctx, u.ID, next.Key); !yes {
			t.Fatalf("round %d: the replacement was not imported", i)
		}
		gone = next.Key
	}
}

// After the first success the flush sends every waiting change, in as many
// batches as it takes.
func TestTraktFlushSendsEveryWaitingChange(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	u := &core.User{ID: 1}
	defer func(n int) { traktPendingMax = n }(traktPendingMax)
	traktPendingMax = 1
	var titles []core.Title
	for i := range 250 {
		titles = append(titles, core.Title{Key: core.MovieKey(int64(100 + i)), Type: core.TypeMovie, Title: "On Trakt", Released: s.o.Now().Add(-time.Hour)})
	}
	trakt.setTitles(titles...)
	if err := s.Sync(ctx, u); err != nil {
		t.Fatal(err)
	}
	trakt.set(traktFull, traktFull)
	if _, err := s.Mutate(ctx, u, core.MovieKey(10), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	for _, title := range titles[1:] {
		if _, err := s.Mutate(ctx, u, title.Key, false, MembershipWrite); err != nil {
			t.Fatal(err)
		}
	}
	if n := pendingTraktWrites(t, s, u.ID); n != len(titles) {
		t.Fatalf("waiting = %d, want %d", n, len(titles))
	}
	trakt.set(nil, nil)
	if _, err := s.Mutate(ctx, u, titles[0].Key, false, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	s.traktFlushes.Wait()
	if n, sent := pendingTraktWrites(t, s, u.ID), len(trakt.written()); n != 0 || sent != len(titles)+1 {
		t.Fatalf("after the flush: %d waiting, %d sent", n, sent)
	}
}

// While full, a removal waits only for a title the last import listed or
// one whose change already waits: removing a title that is only in Ether
// sends nothing, and removing a waiting add cancels it. Adding and removing
// local titles cannot grow the queue past the bound.
func TestTraktLocalRemovalsWhileFullStayBounded(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	u := &core.User{ID: 1}
	defer func(n int) { traktPendingMax = n }(traktPendingMax)
	traktPendingMax = 1
	trakt.set(traktFull, traktFull)
	local := map[core.RatingKey]core.Title{}
	var keys []core.RatingKey
	for i := range 4 {
		key := core.MovieKey(int64(30 + i))
		local[key] = core.Title{Key: key, Type: core.TypeMovie, Title: "Local", Released: s.o.Now().Add(-time.Hour)}
		keys = append(keys, key)
	}
	s.o.Catalog = fakeCatalog{titles: local}
	for round := range 3 {
		for _, key := range keys {
			if _, err := s.Mutate(ctx, u, key, true, MembershipWrite); err != nil {
				t.Fatal(err)
			}
		}
		for _, key := range keys {
			if _, err := s.Mutate(ctx, u, key, false, MembershipWrite); err != nil {
				t.Fatal(err)
			}
		}
		if n := pendingTraktWrites(t, s, u.ID); n != 0 {
			t.Fatalf("round %d: %d changes waiting after adding and removing local titles", round, n)
		}
	}
	// One title added and removed again leaves nothing, and the removal is
	// not sent.
	if _, err := s.Mutate(ctx, u, keys[0], true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	tries := trakt.tries()
	if result, err := s.Mutate(ctx, u, keys[0], false, MembershipWrite); err != nil || result.TraktPending || trakt.tries() != tries {
		t.Fatalf("removal of a waiting add = %+v, %v, %d tries", result, err, trakt.tries()-tries)
	}
	if n := pendingTraktWrites(t, s, u.ID); n != 0 {
		t.Fatalf("%d changes waiting after add and remove", n)
	}
}

func TestTraktRemovalCanClearTheLimit(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	u := &core.User{ID: 1}
	if err := s.Sync(ctx, u); err != nil {
		t.Fatal(err)
	}
	trakt.set(nil, traktFull)
	if _, err := s.Mutate(ctx, u, core.MovieKey(10), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	if !mustStatus(t, s, u.ID).Full {
		t.Fatal("not marked full")
	}
	// Removals of titles on Trakt still reach a full list, and one that
	// succeeds clears the mark and sends the waiting add.
	trakt.set(nil, nil)
	if result, err := s.Mutate(ctx, u, core.MovieKey(11), false, MembershipWrite); err != nil || result.TraktPending {
		t.Fatalf("removal = %+v, %v", result, err)
	}
	s.traktFlushes.Wait()
	if mustStatus(t, s, u.ID).Full || pendingTraktWrites(t, s, u.ID) != 0 {
		t.Fatal("a successful removal did not clear the mark")
	}
}

func TestOwnerFeedWaitsWhileTraktIsFull(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	ctx := context.Background()
	owner := &core.User{ID: 1}
	trakt.set(nil, traktFull)
	if _, err := s.Mutate(ctx, owner, core.MovieKey(10), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	tries := trakt.tries()
	fresh := core.Title{Key: core.MovieKey(11), Type: core.TypeMovie, Title: "From the feed"}
	if _, err := s.applyOwnerFeedSnapshot(ctx, sourcePlexOwnerRSS, owner, core.WatchlistSnapshot{Titles: []core.Title{fresh}, Complete: true}); err != nil {
		t.Fatal(err)
	}
	if n := pendingTraktWrites(t, s, owner.ID); n != 2 || trakt.tries() != tries {
		t.Fatalf("owner feed while full: %d waiting, %d tries; want 2 waiting, none sent", n, trakt.tries()-tries)
	}
}

func TestCheckStatusShowsTraktFull(t *testing.T) {
	s, trakt := traktSyncSetup(t, Settings{Enabled: true, Trakt: true, CheckHours: 6})
	s.o.Users = func(context.Context) ([]core.User, error) { return []core.User{{ID: 1}}, nil }
	get := func(path string) (int, string) {
		w := httptest.NewRecorder()
		s.Router().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Code, w.Body.String()
	}
	if code, body := get("/users/1/check"); code != 200 || strings.Contains(body, "traktFull") {
		t.Fatalf("GET check = %d %s", code, body)
	}
	trakt.set(nil, traktFull)
	if _, err := s.Mutate(context.Background(), &core.User{ID: 1}, core.MovieKey(10), true, MembershipWrite); err != nil {
		t.Fatal(err)
	}
	if code, body := get("/users/1/check"); code != 200 || !strings.Contains(body, `"traktFull":true`) || !strings.Contains(body, `"traktWriteErrorAt"`) {
		t.Fatalf("GET check when full = %d %s", code, body)
	}
	if code, _ := get("/users/1/trakt-sync"); code == 200 {
		t.Fatal("the per-viewer Trakt direction route is still served")
	}
}
