package playback

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const maxEncoderInputs = 128

type encoderInputKey struct{}

type encoderInputRequestScope struct {
	scope *encoderInputScope
	reads context.Context
}

type encoderInputScope struct {
	lastWrite                atomic.Int64
	written                  atomic.Int64
	pendingWrites            atomic.Int32
	waitingForData           atomic.Int32
	manager                  *Manager
	session                  *session
	source                   *sourceLifetime
	id                       string
	mu                       sync.Mutex
	claimed, sealed, drained bool
	pending                  int
	done                     chan struct{}
	callback                 func(error)
	readCtx                  context.Context
	cancelReads              context.CancelFunc
	pauseDone                chan struct{}
}

func (*encoderInputScope) String() string   { return "encoder input lease" }
func (*encoderInputScope) GoString() string { return "encoder input lease" }

func (m *Manager) encoderInputHolds(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, scope := range m.encoderInputs {
		if scope != nil && scope.session != nil && scope.session.id == id {
			return true
		}
	}
	return false
}

func (m *Manager) ReserveEncoderInput(ctx context.Context, id string, expected core.SourceRetirement) (core.EncoderInputLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	responsibility, ok := expected.(*sourceLifetime)
	if !ok || responsibility == nil {
		return nil, core.ErrNotAvailable
	}
	// Entropy and allocation precede the manager lock. A collision refuses
	// admission before charging capacity; never overwrite another live scope
	// or retry entropy while holding the manager-global lock.
	scope := &encoderInputScope{manager: m, source: responsibility, id: randomID(32), done: make(chan struct{})}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := m.sessions[id]
	if m.closed || s == nil || s.sources != responsibility {
		return nil, core.ErrNotAvailable
	}
	// Source detachment/seal holds m.mu too. No stale session can mint across
	// that boundary or adopt a replacement having the same public ID.
	responsibility.mu.Lock()
	sealed := responsibility.sealed
	responsibility.mu.Unlock()
	if sealed {
		return nil, core.ErrNotAvailable
	}
	if _, exists := m.encoderInputs[scope.id]; exists {
		return nil, core.ErrNotAvailable
	}
	// The registry counts reservations until their producers have drained.
	// Capacity belongs to the manager that serves these inputs.
	if len(m.encoderInputs) >= maxEncoderInputs {
		return nil, core.ErrNotAvailable
	}
	scope.session = s
	if m.encoderInputs == nil {
		m.encoderInputs = make(map[string]*encoderInputScope)
	}
	m.encoderInputs[scope.id] = scope
	return scope, nil
}

// ReserveSiblingInput gives a speculative encoder an independent reader scope
// over the same source lifetime.
func (s *encoderInputScope) ReserveSiblingInput(ctx context.Context) (core.EncoderInputLease, error) {
	return s.manager.ReserveEncoderInput(ctx, s.session.id, s.source)
}

func (s *encoderInputScope) ClaimInput(callback func(error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claimed || s.sealed || callback == nil {
		return core.ErrNotAvailable
	}
	s.claimed, s.callback = true, callback
	s.readCtx, s.cancelReads = context.WithCancel(context.Background())
	return nil
}

// EncoderInputFlowingSince also counts a source write held by socket
// backpressure: bytes are available even if FFmpeg has stopped reading.
func (s *encoderInputScope) EncoderInputFlowingSince(since time.Time) bool {
	return s.pendingWrites.Load() > 0 || s.lastWrite.Load() > since.UnixNano()
}

// EncoderInputWroteSince reports a completed source write after since. Unlike
// EncoderInputFlowingSince it ignores a write held by a reader that stopped
// reading, so it proves the encoder is still consuming its input.
func (s *encoderInputScope) EncoderInputWroteSince(since time.Time) bool {
	return s.lastWrite.Load() > since.UnixNano()
}

// EncoderInputWritten is the number of source bytes delivered to the encoder
// over the life of this input, across its runs.
func (s *encoderInputScope) EncoderInputWritten() int64 { return s.written.Load() }

// EncoderInputWaitingForData reports a scoped response waiting for its
// producer. A concurrent response blocked on writing still has bytes ready.
func (s *encoderInputScope) EncoderInputWaitingForData() bool {
	return s.waitingForData.Load() > 0 && s.pendingWrites.Load() == 0
}

func (s *encoderInputScope) InputDone() <-chan struct{} { return s.done }
func (s *encoderInputScope) InputErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.done:
		return nil
	default:
		return core.ErrEncoderInputPending
	}
}
func (s *encoderInputScope) matches(g *generation) bool {
	return g != nil && g.sess == s.session && g.sess.sources == s.source
}
func (s *encoderInputScope) sourceActive() bool {
	s.source.mu.Lock()
	defer s.source.mu.Unlock()
	return !s.source.sealed
}
func (s *encoderInputScope) HeadersForInput(input string) (map[string]string, error) {
	if _, err := s.inputGeneration(input); err != nil {
		return nil, err
	}
	return map[string]string{core.EncoderInputScopeHeader: s.id}, nil
}

// SubtitleInputCooldown preserves the provider error when FFmpeg can only
// report a failed or truncated HTTP read. The lease must match the exact input.
func (s *encoderInputScope) SubtitleInputCooldown(input string) func() error {
	g, err := s.inputGeneration(input)
	if err != nil {
		return nil
	}
	previous := g.subtitleCooldown.Load()
	return func() error {
		if failure := g.subtitleCooldown.Load(); failure != nil && failure != previous && core.SourceRetryAt(*failure).After(s.manager.now()) {
			return *failure
		}
		return nil
	}
}

func (s *encoderInputScope) ZeroSeekInput(ctx context.Context, input string) (string, bool) {
	if _, err := s.inputGeneration(input); err != nil {
		return "", false
	}
	return s.manager.ZeroSeekInput(ctx, input)
}

func (s *encoderInputScope) AwaitInputKeyframes(ctx context.Context, input string) []core.KeyframePoint {
	g, err := s.inputGeneration(input)
	if err != nil {
		return nil
	}
	g.mu.Lock()
	points, deadline := g.info.Keyframes, g.admissionIndexDeadline
	longAdmission := g.admissionIndexExtended
	g.mu.Unlock()
	if len(points) > 0 {
		return g.infoSnapshot().Keyframes
	}
	if longAdmission {
		// Decision and start may follow each other for the same generation.
		// Give the manifest the remainder of the shared admission window.
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	select {
	case <-ctx.Done():
	case <-s.done:
	case <-g.indexReady:
	}
	return g.infoSnapshot().Keyframes
}

func (s *encoderInputScope) inputGeneration(input string) (*generation, error) {
	u, err := url.Parse(input)
	origin, originErr := url.Parse(s.manager.baseURL)
	if err != nil || originErr != nil || u.Scheme != "http" || u.Scheme != origin.Scheme || u.Host != origin.Host || u.User != nil || u.Fragment != "" || u.RawPath != "" || u.Opaque != "" || u.ForceQuery {
		return nil, core.ErrNotAvailable
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q) > 1 {
		return nil, core.ErrNotAvailable
	}
	var wantCluster int64
	if len(q) == 1 {
		switch {
		case len(q["background"]) == 1 && q.Get("background") == "1":
		case len(q["cluster"]) == 1:
			raw := q.Get("cluster")
			c, parseErr := strconv.ParseInt(raw, 10, 64)
			if parseErr != nil || c <= 0 || strconv.FormatInt(c, 10) != raw {
				return nil, core.ErrNotAvailable
			}
			wantCluster = c
		default:
			return nil, core.ErrNotAvailable
		}
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "src" {
		return nil, core.ErrNotAvailable
	}
	m := s.manager
	m.mu.Lock()
	// Validate the supplied issued generation. Never replace it with a lookup
	// of whichever generation happens to be current now.
	g := m.tokens[parts[1]+"/"+parts[2]]
	valid := !m.closed && m.encoderInputs[s.id] == s && s.matches(g) && s.sourceActive()
	m.mu.Unlock()
	s.mu.Lock()
	valid = valid && s.claimed && !s.sealed
	s.mu.Unlock()
	if !valid {
		return nil, core.ErrNotAvailable
	}
	if wantCluster > 0 {
		if _, ok := g.validIndexedCluster(wantCluster); !ok {
			return nil, core.ErrNotAvailable
		}
	}
	return g, nil
}
func (s *encoderInputScope) begin(g *generation) (context.Context, func(), bool) {
	s.mu.Lock()
	if !s.claimed || s.sealed || s.pauseDone != nil || !s.matches(g) || !s.sourceActive() {
		s.mu.Unlock()
		return nil, nil, false
	}
	s.pending++
	readCtx := s.readCtx
	s.mu.Unlock()
	var once sync.Once
	return readCtx, func() {
		once.Do(func() {
			s.mu.Lock()
			s.pending--
			if s.pending == 0 && s.pauseDone != nil {
				close(s.pauseDone)
			}
			s.mu.Unlock()
			s.drain()
		})
	}, true
}
func (s *encoderInputScope) PauseInput() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pauseDone == nil {
		s.pauseDone = make(chan struct{})
		if s.cancelReads != nil {
			s.cancelReads()
		}
		if s.pending == 0 {
			close(s.pauseDone)
		}
	}
	return s.pauseDone
}

func (s *encoderInputScope) ResumeInput() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pauseDone != nil && s.pending == 0 && !s.sealed {
		s.pauseDone = nil
		s.readCtx, s.cancelReads = context.WithCancel(context.Background())
	}
}

func (s *encoderInputScope) SealInput() {
	s.mu.Lock()
	s.sealed = true
	if s.cancelReads != nil {
		s.cancelReads()
	}
	s.mu.Unlock()
	s.drain()
}
func (s *encoderInputScope) drain() {
	s.mu.Lock()
	if !s.sealed || s.pending != 0 || s.drained {
		s.mu.Unlock()
		return
	}
	s.drained = true
	callback := s.callback
	s.mu.Unlock()
	m := s.manager
	m.mu.Lock()
	if m.encoderInputs[s.id] == s {
		delete(m.encoderInputs, s.id)
	}
	m.mu.Unlock()
	// Ownership is released and the immutable result is visible before either
	// the completion channel or the trusted reentrant callback can be observed.
	close(s.done)
	if callback != nil {
		callback(nil)
	}
}

func (m *Manager) encoderInputRequest(r *http.Request, g *generation) (*http.Request, error) {
	if r.URL.Query().Has("textBurn") {
		return nil, core.ErrNotAvailable
	}
	values := r.Header.Values(core.EncoderInputScopeHeader)
	if len(values) == 0 {
		return r, nil
	}
	if len(values) != 1 || values[0] == "" {
		return nil, core.ErrNotAvailable
	}
	m.mu.Lock()
	scope := m.encoderInputs[values[0]]
	valid := scope != nil && !m.closed && m.tokens[g.sess.id+"/"+g.token] == g && scope.matches(g) && scope.sourceActive()
	m.mu.Unlock()
	if !valid {
		return nil, errors.New("playback: unverified encoder input")
	}
	scope.mu.Lock()
	valid = scope.claimed && !scope.sealed && scope.pauseDone == nil
	reads := scope.readCtx
	scope.mu.Unlock()
	if !valid {
		return nil, errors.New("playback: unverified encoder input")
	}
	return r.WithContext(context.WithValue(r.Context(), encoderInputKey{}, encoderInputRequestScope{scope, reads})), nil
}

var _ core.PlaybackEncoderInputs = (*Manager)(nil)
