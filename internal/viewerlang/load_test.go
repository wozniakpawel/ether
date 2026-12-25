package viewerlang

import (
	"context"
	"errors"
	"testing"
)

// While one caller reads the database, the lock is free and other callers get
// the choices from before at once, without a second read.
func TestPagesDoNotWaitForTheDatabase(t *testing.T) {
	ctx := context.Background()
	s := New(nil, nil)
	reads, started, release := 0, make(chan struct{}), make(chan error)
	s.query = func(context.Context) (map[int64]string, error) {
		reads++
		started <- struct{}{}
		if err := <-release; err != nil {
			return nil, err
		}
		return map[int64]string{7: "pl-PL"}, nil
	}
	first := make(chan string)
	go func() { first <- s.Language(ctx, 7) }()
	<-started
	if !s.mu.TryLock() {
		t.Fatal("the lock is held during the read")
	}
	s.mu.Unlock()
	// These would start a second read, or never return, if they waited.
	if got := s.Language(ctx, 7); got != "" {
		t.Fatalf("a page during the first read got %q", got)
	}
	if got := s.Languages(ctx); len(got) != 0 {
		t.Fatalf("languages during the first read: %v", got)
	}
	release <- nil
	if got := <-first; got != "pl-PL" {
		t.Fatalf("the reading caller got %q", got)
	}
	if got := s.Language(ctx, 7); got != "pl-PL" || reads != 1 || s.Generation() != 1 {
		t.Fatalf("after the read: %q, %d reads, generation %d", got, reads, s.Generation())
	}

	// A read that fails keeps the choices, and a read that began earlier
	// does not replace a later one.
	go func() { first <- s.other(s.reload(ctx)[7]) }()
	<-started
	s.mu.Lock()
	s.applied = s.sequence // a later read was stored meanwhile
	s.choices = map[int64]string{7: "de-DE"}
	s.mu.Unlock()
	release <- nil
	if got := <-first; got != "de-DE" {
		t.Fatalf("an older read replaced a newer one: %q", got)
	}
	go func() { first <- s.other(s.reload(ctx)[7]) }()
	<-started
	release <- errors.New("database is away")
	if got := <-first; got != "de-DE" {
		t.Fatalf("a failed read lost the choices: %q", got)
	}
}
