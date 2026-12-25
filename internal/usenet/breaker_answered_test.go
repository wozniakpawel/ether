package usenet

import (
	"errors"
	"testing"
	"time"
)

// A provider that another one stands in for gets no BODY for a long time. Its
// answers to keepalives end the notice that it is down, once. When its articles
// still fail it stays down, and the next answer has to wait longer.
func TestAnsweredKeepaliveEndsCommandFailures(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	b := newBreaker(time.Second, time.Minute, 2, func() time.Time { return now })
	var states []string
	b.onTransition = func(_, state string, _, _ time.Duration, _ error) { states = append(states, state) }
	state := func() string {
		b.mu.Lock()
		defer b.mu.Unlock()
		s, _ := b.reportedLocked()
		return s
	}
	down := errors.New("400 down")
	fail := func() {
		for range 2 {
			b.commandFailure(down)
		}
	}
	expect := func(what, want string) {
		t.Helper()
		if got := state(); got != want {
			t.Fatalf("%s: %s, want %s", what, got, want)
		}
	}
	fail()
	expect("two refused articles", StateBackoff)
	b.answered()
	expect("an answer during the backoff", StateBackoff)
	now = now.Add(2 * time.Second)
	expect("the backoff alone", StateBackoff)
	b.answered()
	expect("an answer after it", StateOK)
	b.commandFailure(down)
	expect("one refused article", StateOK)

	b.commandFailure(down)
	expect("its articles still fail", StateBackoff)
	now = now.Add(answerWaitMin - time.Second)
	b.answered()
	expect("the next answer too early", StateBackoff)
	now = now.Add(2 * time.Second)
	b.answered()
	expect("the next answer in time", StateOK)
	fail()
	now = now.Add(answerWaitMin + time.Second)
	b.answered()
	expect("it has to wait twice as long", StateBackoff)
	now = now.Add(answerWaitMin)
	b.answered()
	expect("twice as long", StateOK)

	b.success()
	fail()
	now = now.Add(2 * time.Second)
	b.answered()
	expect("after an article everything begins anew", StateOK)
	if len(states)%2 != 0 || states[0] != StateBackoff || states[1] != StateOK {
		t.Fatalf("reported %v", states)
	}
}
