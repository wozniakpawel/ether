package debrid

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// failingServer plays a film whose TorBox server answers with 503 for some time
// after a quiet minute. A player reads on in 32 MB pieces and asks again half a
// second after an error. It returns how many requests got the 503, the most in
// one second, and how long after the end of it the film went on.
func failingServer(t *testing.T, fails time.Duration) (refused, most int, resumed time.Duration) {
	t.Helper()
	svc, raw := laneRig(t, "torbox")
	var from time.Time
	var at []time.Time
	cdn := &laneCDN{rate: 60e6 / 8, pieces: map[int64]bool{}}
	cdn.refuse = func(int) *http.Response {
		cdn.mu.Lock()
		defer cdn.mu.Unlock()
		if from.IsZero() || time.Since(from) >= fails {
			return nil
		}
		at = append(at, time.Now())
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}}
	}
	engine := newFixtureEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: cdn}})
	ctx, cancel := context.WithCancel(core.WithExplicitPlay(t.Context()))
	defer func() {
		cancel()
		engine.Close()
		time.Sleep(10 * time.Second)
	}()
	opened, err := engine.Open(ctx, "film", raw)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	src := opened.(*httpSource)
	src.SetPlaybackRate(28e6 / 8)
	const piece = 32 << 20
	buf := make([]byte, 512<<10)
	pos := int64(0)
	read := func() error {
		rctx, done := src.WithDirectRange(ctx, pos, piece)
		defer done()
		for end := pos + piece; pos < end; {
			n, err := src.ReadAtContext(rctx, buf, pos)
			if err != nil {
				return err
			}
			pos += int64(n)
			if since := time.Since(from); !from.IsZero() && since >= fails && resumed == 0 {
				resumed = since - fails + 1
			}
		}
		return nil
	}
	if err := read(); err != nil {
		t.Fatal(err)
	}
	cdn.mu.Lock()
	from = time.Now()
	cdn.mu.Unlock()
	for stop := from.Add(fails + time.Minute); ; {
		err := read()
		if err == nil && resumed > 0 {
			break
		}
		if time.Now().After(stop) {
			t.Fatalf("the film does not go on: %v", err)
		}
		if err != nil {
			time.Sleep(500 * time.Millisecond)
		}
	}
	cdn.mu.Lock()
	defer cdn.mu.Unlock()
	first := 0
	for i := range at {
		for at[i].Sub(at[first]) >= time.Second {
			first++
		}
		if at[i].Sub(at[0]) > time.Second { // the ones under way when it began
			most = max(most, i-first+1)
		}
	}
	return len(at), most, resumed
}

// TorBox counts the requests it refuses. While its server fails, a film asks once
// a second, however many requests it is read with, and goes on soon afterwards.
func TestFailingTorBoxServerIsAskedOnceASecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refused, most, resumed := failingServer(t, 30*time.Second)
		t.Logf("%d requests refused, at most %d in a second, the film went on after %v", refused, most, resumed)
		if refused > 36 || most > 2 {
			t.Errorf("%d requests refused in 30 s, up to %d in a second; want one a second", refused, most)
		}
		if resumed > 2*time.Second {
			t.Errorf("the film went on %v after the server did", resumed)
		}
	})
	// An error that is over at once is hardly a wait.
	synctest.Test(t, func(t *testing.T) {
		if _, _, resumed := failingServer(t, 100*time.Millisecond); resumed > 500*time.Millisecond {
			t.Errorf("the film went on %v after a short error", resumed)
		}
	})
}

// The connection that comes free goes to the read the picture waits for, and it
// is the one that asks. Those that read ahead wait for its answer.
func TestWhoAsksAFailingServerIsDecidedAtTheConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s serverErrors
		s.answered(false, http.StatusServiceUnavailable)
		if err := s.wait(t.Context()); err != nil { // read ahead: due, but no connection yet
			t.Fatal(err)
		}
		if err := s.wait(t.Context()); err != nil { // the picture's read
			t.Fatal(err)
		}
		if try, err := s.claim(); !try || err != nil {
			t.Fatalf("the read that got the connection may not ask: %v", err)
		}
		if try, err := s.claim(); try || err != errServerAsked {
			t.Fatalf("two ask at once: %v", err)
		}
		waited := make(chan error, 1)
		go func() { waited <- s.wait(t.Context()) }()
		synctest.Wait()
		s.answered(true, http.StatusServiceUnavailable)
		if err := <-waited; err != errServerStillFails {
			t.Fatalf("a failed try does not count for those who wait: %v", err)
		}
		if err := s.wait(t.Context()); err != nil {
			t.Fatal(err)
		}
		if try, _ := s.claim(); !try {
			t.Fatal("nobody asks after a failed try")
		}
		// This one stays silent. After two seconds the next may ask as well.
		silent := time.Now()
		if err := s.wait(t.Context()); err != nil || time.Since(silent) != serverErrorPatience {
			t.Fatalf("waited %v for a silent try: %v", time.Since(silent), err)
		}
		if try, _ := s.claim(); !try {
			t.Fatal("nobody asks beside a silent try")
		}
		// One that ends without an answer leaves its place at once.
		s.answered(true, 0)
		if try, _ := s.claim(); !try {
			t.Fatal("nobody asks after a try was cancelled")
		}
		go func() { waited <- s.wait(t.Context()) }()
		synctest.Wait()
		s.answered(true, http.StatusPartialContent)
		if err := <-waited; err != nil {
			t.Fatal(err)
		}
		if try, err := s.claim(); try || err != nil {
			t.Fatalf("a server that answers again is still asked one by one: %v", err)
		}
	})
}
