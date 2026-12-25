package core

import (
	"testing"
	"testing/synctest"
	"time"
)

// WaitLive gives each recorded lookup at most limit after it started, joins
// only live lookups (Mark records nothing to wait for), and stops on a newer
// keystroke.
func TestSearchPendingWaitLive(t *testing.T) {
	synctest.Test(t, testSearchPendingWaitLive)
}

func testSearchPendingWaitLive(t *testing.T) {
	var none *SearchPending
	if none.WaitLive(t.Context(), time.Second) {
		t.Fatal("nil collector waited")
	}

	p := &SearchPending{}
	p.Mark()
	start := time.Now()
	if p.WaitLive(t.Context(), time.Second) || time.Since(start) > 0 {
		t.Fatal("a plain Mark (AI search) was waited for")
	}

	// Started long ago: the limit is already spent, so nothing waits.
	p = &SearchPending{}
	p.MarkLive(make(chan struct{}), time.Now().Add(-2*time.Second), nil)
	start = time.Now()
	if p.WaitLive(t.Context(), time.Second) || time.Since(start) > 0 {
		t.Fatal("waited past the lookup's limit")
	}

	// A fast lookup is joined.
	done := make(chan struct{})
	p = &SearchPending{}
	p.MarkLive(done, time.Now(), nil)
	go func() { time.Sleep(30 * time.Millisecond); close(done) }()
	if !p.WaitLive(t.Context(), time.Second) || !p.Pending() {
		t.Fatal("fast lookup not joined")
	}

	// A newer keystroke ends the wait.
	superseded := make(chan struct{})
	p = &SearchPending{}
	p.MarkLive(make(chan struct{}), time.Now(), superseded)
	close(superseded)
	start = time.Now()
	if p.WaitLive(t.Context(), time.Second) || time.Since(start) > 0 {
		t.Fatal("a superseded search kept waiting")
	}
}
