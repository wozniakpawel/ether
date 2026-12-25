package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// A TorBox server that answers a film with an error (5xx, without a time to
// wait) is asked for that film by one request at a time, at most once a second,
// until one is served. A film is read with several requests at once, and each
// would ask again by itself: TorBox counts all of them, and one answer tells as
// much as six. The others share it: they wait, and a failed try is one for all.
type serverErrors struct {
	mu       sync.Mutex
	failures int           // in a row; 0 while the server answers
	next     time.Time     // no try before this
	changed  chan struct{} // closed when a try has an answer
}

// serverErrorPause is the longest time between two tries. The first come sooner:
// most errors are over at once.
const serverErrorPause = time.Second

// serverErrorPatience is how long the others wait for the answer to a try. One
// that stays silent does not keep them from asking.
const serverErrorPatience = 2 * time.Second

var (
	errServerStillFails = fmt.Errorf("the server still answers with an error: %w", core.ErrSourceUnavailable)
	errServerAsked      = errors.New("another request asks the server") // wait for its answer
)

func (s *serverErrors) changedLocked() {
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

// wait returns when the next try is due. An error says that a try has failed
// meanwhile. Who asks is decided only once a connection is free (claim): the
// picture that waits gets that one before what is read ahead.
func (s *serverErrors) wait(ctx context.Context) error {
	s.mu.Lock()
	seen := s.failures
	for s.failures > 0 {
		if s.failures != seen {
			s.mu.Unlock()
			return errServerStillFails
		}
		wait := time.Until(s.next)
		if wait <= 0 {
			break
		}
		if s.changed == nil {
			s.changed = make(chan struct{})
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
		s.mu.Lock()
	}
	s.mu.Unlock()
	return nil
}

// claim is asked right before a request is sent. While the server fails, the
// caller asks for all (try) and has to call answered with what came, or he must
// not send: somebody asks already, or it is too early.
func (s *serverErrors) claim() (try bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failures == 0 {
		return false, nil
	}
	if time.Until(s.next) > 0 {
		return false, errServerAsked
	}
	s.next = time.Now().Add(serverErrorPatience)
	return true, nil
}

// answered notes the answer to a request: status 0 is none. Of the requests that
// were under way when the first one failed only that one counts.
func (s *serverErrors) answered(try bool, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case status == http.StatusOK || status == http.StatusPartialContent:
		s.failures = 0
	case status >= 500 && (try || s.failures == 0):
		s.failures++
		s.next = time.Now().Add(min(time.Duration(s.failures*s.failures)*150*time.Millisecond, serverErrorPause))
	case !try:
		return
	default:
		s.next = time.Now() // cancelled, or no answer about the server: the next one may ask
	}
	s.changedLocked()
}

// sharesServerErrors reports a read of a film on TorBox that somebody waits for
// or that runs ahead of him.
func (f *remoteFile) sharesServerErrors(ctx context.Context, provider string, background bool) bool {
	return !background && !isAnalysisRead(ctx) && !core.IsSubtitleRead(ctx) && f.e.mediaRoute(provider).key == config.DebridTorBox
}
