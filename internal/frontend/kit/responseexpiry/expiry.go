// Package responseexpiry collects the earliest time a response can change
// without a data write. Readers can report boundaries through a request context.
package responseexpiry

import (
	"context"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type key struct{}

type Expiry struct {
	probe    func(context.Context) (time.Time, error)
	once     sync.Once
	fallback time.Time
	err      error

	mu                   sync.Mutex
	until                time.Time
	scoped               bool
	needsFallback        bool
	availabilityScoped   bool
	availabilityFallback bool
	trackAvailability    bool
	partial              bool
	unread               bool
	// Clock tells Note what is over. Without one nothing is.
	Clock func() time.Time
	// epoch is the home-work epoch when tracking began. A partial response
	// stays valid while it is current (core.HomeWorkEpoch).
	epoch  uint64
	checks Checks
}

func Track(ctx context.Context, probe func(context.Context) (time.Time, error)) (context.Context, *Expiry) {
	e := &Expiry{probe: probe, epoch: core.HomeWorkEpochFor(ctx)}
	return context.WithValue(ctx, key{}, e), e
}

func From(ctx context.Context) *Expiry {
	e, _ := ctx.Value(key{}).(*Expiry)
	return e
}

// Never is the end of a response that nobody may keep.
var Never = time.Unix(1, 0)

// Note limits the response to at. One that has come already says that something
// could not be read (Unread).
func Note(ctx context.Context, at time.Time) {
	if e := From(ctx); e != nil {
		if !at.IsZero() && e.Clock != nil && !at.After(e.Clock()) {
			e.MarkUnread()
		}
		e.Limit(at)
	}
}

// MarkUnread notes that a part of the response could not be read.
func (e *Expiry) MarkUnread() {
	if e != nil {
		e.mu.Lock()
		e.unread = true
		e.mu.Unlock()
	}
}

// Unread reports whether a part of the response could not be read.
func (e *Expiry) Unread() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.unread
}

// ReportScope marks a reader that knows the membership and ordering deadline,
// including the case where no transition is pending.
func ReportScope(ctx context.Context) {
	if e := From(ctx); e != nil {
		e.mu.Lock()
		e.scoped = true
		e.mu.Unlock()
	}
}

// RequireFallback marks a response built partly from an unscoped reader.
func RequireFallback(ctx context.Context) {
	if e := From(ctx); e != nil {
		e.mu.Lock()
		e.needsFallback = true
		e.mu.Unlock()
	}
}

// ApplyFallback is used by composite readers and by responses with no scoped
// report. Probe the generic schedule only once per build.
func (e *Expiry) ApplyFallback(ctx context.Context) error {
	until, err := e.fallbackBoundary(ctx)
	e.Limit(until)
	return err
}

func (e *Expiry) Resolve(ctx context.Context) (time.Time, error) {
	e.mu.Lock()
	probe := !e.scoped || e.needsFallback
	e.mu.Unlock()
	if probe {
		if err := e.ApplyFallback(ctx); err != nil {
			return time.Time{}, err
		}
	}
	return e.Until(), nil
}

func (e *Expiry) fallbackBoundary(ctx context.Context) (time.Time, error) {
	e.once.Do(func() {
		if e.probe != nil {
			e.fallback, e.err = e.probe(ctx)
		}
	})
	return e.fallback, e.err
}

// Partition keeps an inner browse cache from reusing a result computed on
// the other side of the boundary that caused the wire cache to miss.
func Partition(ctx context.Context) string {
	if e := From(ctx); e != nil && e.probe != nil {
		RequireFallback(ctx)
		if until, err := e.fallbackBoundary(ctx); err == nil {
			return "|release:" + strconv.FormatInt(until.Unix(), 10)
		}
	}
	return ""
}

func (e *Expiry) Limit(at time.Time) {
	if at.IsZero() {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.until.IsZero() || at.Before(e.until) {
		e.until = at
	}
}

func (e *Expiry) Until() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.until
}

// Valid has no duration cap. Each response cache can apply its own TTL too.
func Valid(until, now time.Time) bool {
	return until.IsZero() || now.Before(until)
}

// TrackAvailability lets a wire cache opt into scoped gate validation.
func (e *Expiry) TrackAvailability() {
	e.trackAvailability = true
}

func (e *Expiry) TracksAvailability() bool {
	return e != nil && e.trackAvailability
}

// ReportAvailabilityScope marks a page whose listing used indexed availability.
func ReportAvailabilityScope(ctx context.Context) {
	if e := From(ctx); e != nil {
		e.mu.Lock()
		e.availabilityScoped = true
		e.mu.Unlock()
	}
}

func (e *Expiry) RequireAvailabilityFallback() {
	if e != nil {
		e.mu.Lock()
		e.availabilityFallback = true
		e.mu.Unlock()
	}
}

func (e *Expiry) AvailabilityScoped() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.availabilityScoped && !e.availabilityFallback
}

// Checks are membership dependencies of a cached response. They can renew a
// deadline in place when a check extends evidence without changing membership.
type Checks []func(context.Context) bool

func (checks Checks) Valid(ctx context.Context) bool {
	for _, check := range checks {
		if !check(ctx) {
			return false
		}
	}
	return true
}

// Failed names every check that no longer holds by the function that made it.
func (checks Checks) Failed(ctx context.Context) (failed []string) {
	for _, check := range checks {
		if !check(ctx) {
			name := "unknown"
			if fn := runtime.FuncForPC(reflect.ValueOf(check).Pointer()); fn != nil {
				name = fn.Name()[strings.LastIndexByte(fn.Name(), '/')+1:]
			}
			failed = append(failed, name)
		}
	}
	return failed
}

func (e *Expiry) Checks() Checks {
	return e.responseChecks(true)
}

// DeliveryChecks revalidates the rows that are present in a partial response.
func (e *Expiry) DeliveryChecks() Checks {
	return e.responseChecks(false)
}

func (e *Expiry) responseChecks(forCache bool) Checks {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	checks := append(Checks(nil), e.checks...)
	if forCache && e.partial {
		// The response lacks what deferred work had not produced yet. It
		// stays valid until some of that work finishes, which advances the
		// epoch; rebuilding it before then would produce the same response.
		epoch := e.epoch
		checks = append(checks, func(context.Context) bool { return core.HomeWorkEpoch() == epoch })
	}
	return checks
}

func (e *Expiry) MarkPartial() {
	if e != nil {
		e.mu.Lock()
		e.partial = true
		e.mu.Unlock()
	}
}

func (e *Expiry) Partial() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.partial
}

func (e *Expiry) Depend(checks Checks) {
	if e != nil && len(checks) != 0 {
		e.mu.Lock()
		e.checks = append(e.checks, checks...)
		e.mu.Unlock()
	}
}

// Fork isolates a retained row's dependencies from the sibling rows.
func Fork(ctx context.Context) (context.Context, *Expiry, func()) {
	parent := From(ctx)
	var probe func(context.Context) (time.Time, error)
	if parent != nil {
		probe = parent.probe
		if probe != nil {
			probe = parent.fallbackBoundary
		}
	}
	ctx, child := Track(ctx, probe)
	if parent != nil {
		child.Clock = parent.Clock
	}
	return ctx, child, func() {
		if parent == nil {
			return
		}
		child.mu.Lock()
		defer child.mu.Unlock()
		parent.Limit(child.until)
		parent.mu.Lock()
		defer parent.mu.Unlock()
		parent.checks = append(parent.checks, child.checks...)
		parent.partial = parent.partial || child.partial
		parent.unread = parent.unread || child.unread
		parent.scoped = parent.scoped || child.scoped
		parent.needsFallback = parent.needsFallback || child.needsFallback
	}
}
