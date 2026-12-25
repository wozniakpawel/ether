package resolver

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// LaunchAction instructs RunRankedWindow how to handle candidate next during
// a fill pass.
type LaunchAction int

const (
	// LaunchAllow permits launching candidate next (subject to window capacity
	// and the grab-hedge delay).
	LaunchAllow LaunchAction = iota
	// LaunchHold stops filling for now; if holdUntil is non-zero the window
	// wakes at holdUntil to re-check.
	LaunchHold
	// LaunchSkip marks candidate next skipped without launching it and advances
	// to the following candidate.
	LaunchSkip
)

// RankedWindowOutcome describes how RunRankedWindow finished.
type RankedWindowOutcome[R any] struct {
	// Winner is the winning candidate's index, or -1 if no candidate won.
	Winner int
	// Lead is the lead candidate's index when Winner won (Winner != Lead means
	// an equivalent or immediate-overtake backup won while Lead was still open).
	Lead int
	// Result holds the winning result when Winner >= 0.
	Result R
	// Err is non-nil when ctx was cancelled before any candidate won.
	Err error

	// LeadAge is how long the lead's grace had run when the window decided,
	// counted from its grace origin (GraceStart, or its start).
	LeadAge time.Duration
	// Waited is how long the winner waited after it was healthy, or, when
	// the lead won, how long the first healthy backup waited for it.
	Waited time.Duration
	// Immediate is set when ImmediateOvertake let the winner pass the lead.
	Immediate bool
	// Early is set when an equivalent backup won before the lead's grace,
	// counted from its own start, would have let it: through GraceStart or
	// ReadyCap.
	Early bool
	// Capped is set when ReadyCap, not the grace, ended the lead's wait.
	Capped bool
}

// RankedWindowConfig configures RunRankedWindow.
type RankedWindowConfig[R any] struct {
	// Count is the number of candidates in rank order.
	Count int
	// Width is the steady-state concurrency (defaults to 2).
	Width int
	// WideWidth is the widened concurrency for equivalent candidates after two
	// confirmed failures (defaults to 4).
	WideWidth int
	// Grace is how long a lead may remain in flight before an equivalent ready
	// backup overtakes it or a stalled lead yields an extra slot (defaults to
	// RankedSourceGrace).
	Grace time.Duration
	// GraceFor, when non-nil and returning a positive duration, replaces Grace
	// for the pair (lead, other): how long lead may stay in flight before
	// other overtakes it. Used to hold a better-quality lead longer.
	GraceFor func(lead, other int) time.Duration

	// Run executes candidate i in its own goroutine. finalWave is true when
	// i >= Count-Width.
	Run func(ctx context.Context, i int, finalWave bool) R
	// Succeeded reports whether result r is a winning result.
	Succeeded func(r R) bool
	// ConfirmedFailure reports whether a failed result counts toward the
	// two-confirmed-failure widening threshold (permanent failures; never
	// timeouts or transient provider errors).
	ConfirmedFailure func(r R) bool
	// IgnoreFailure, when non-nil and returning true for a failed result,
	// marks the candidate done without counting it as a failure or confirmed
	// failure.
	IgnoreFailure func(r R) bool
	// Equivalent reports whether candidate other may overtake lead after Grace
	// or occupy a stalled/widened window slot beside lead. When nil, all
	// candidates are considered equivalent.
	Equivalent func(lead, other int) bool
	// ImmediateOvertake, when non-nil and returning true, allows a ready
	// candidate other to overtake an in-flight lead without waiting for Grace.
	ImmediateOvertake func(lead, other int) bool
	// BackupDeadline gives a ready candidate its own overtake deadline.
	// A nonzero deadline replaces the usual pairwise grace.
	// leadLaunched is the actual window launch, before AdjustStart.
	BackupDeadline func(lead, other int, r R, leadLaunched, readyAt time.Time) time.Time
	// FirstReady ends the window as soon as a designated candidate succeeds.
	FirstReady func(i int) bool
	// PreferHigherReady keeps the highest-ranked healthy backup ahead of
	// other backups while the lead's grace is still being settled.
	PreferHigherReady bool
	// SpendsGrab reports whether candidate i consumes an indexer grab and
	// should therefore join a single healthy-so-far in-flight open only as a
	// hedge after HedgeDelay.
	SpendsGrab func(i int) bool
	// HedgeDelay returns the delay before a grab-spending candidate joins a
	// single in-flight open (defaults to DefaultHealthHedgeDelay).
	HedgeDelay func(i int) time.Duration
	// AdjustStart, when non-nil, may backdate candidate i's start time (for
	// example when descriptor preparation already consumed part of its grace).
	AdjustStart func(i int, now time.Time) time.Time
	// GraceStart, when non-nil, may return an earlier origin for candidate
	// i's overtake grace than its start (for example when the Play's source
	// discovery began), so a lead that starts late gets no fresh grace. It
	// only decides when an already healthy equivalent backup may win; slot
	// capacity and grab hedges still count from the start.
	GraceStart func(i int) time.Time
	// ReadyCap, when non-nil and positive, caps how long lead may still hold
	// a healthy equivalent backup: the backup wins at the earlier of the
	// lead's grace end and its own ready time plus ReadyCap(lead).
	ReadyCap func(lead int) time.Duration
	// EarlyEquivalent, when non-nil, must also hold for a backup to use
	// GraceStart or ReadyCap; any other equivalent backup waits the grace
	// counted from the lead's start, as without them.
	EarlyEquivalent func(lead, other int) bool
	// BeforeLaunch, when non-nil, runs in the coordinator goroutine before
	// capacity and grab-hedge checks for candidate next.
	BeforeLaunch func(lead, next, inflight int, leadStarted time.Time, leadDone bool) (action LaunchAction, holdUntil time.Time)
	// OnLaunch, when non-nil, runs in the coordinator goroutine immediately
	// before starting candidate i.
	OnLaunch func(i int)
	// OnResult, when non-nil, runs in the coordinator goroutine when candidate
	// i finishes while ctx is still live.
	OnResult func(i int, r R)
	// OnReadyWaiting, when non-nil, runs in the coordinator goroutine once
	// for each candidate that succeeded while the window still waits on the
	// better-ranked lead. It must not block, and it cannot change which
	// candidate wins.
	OnReadyWaiting func(lead, ready int, r R)
	// OnDrop, when non-nil, runs during teardown (after cancelling in-flight
	// workers and joining all worker goroutines) once for every completed
	// non-winning result. recorded is true if OnResult was already called for
	// that result, and false if the result finished during cancellation or win
	// teardown. Callers must release any resources held by r (such as closing
	// a losing ByteSource).
	OnDrop func(i int, r R, recorded bool)
}

type rankedItem[R any] struct {
	index int
	res   R
}

// RunRankedWindow executes ranked candidates with a sliding window: two checks
// stay in flight in rank order, and when one fails the next starts immediately.
// Until a check fails, a candidate that spends an indexer grab joins a single
// in-flight check only as a hedge after HedgeDelay. The best-ranked candidate
// (the "lead") wins when it succeeds; a later equivalent ready candidate may
// overtake the lead after Grace. A lead still unanswered after Grace stops
// holding a slot for one equivalent backup, and after two confirmed failures
// the window widens to WideWidth for candidates equivalent to the lead. All
// losing workers are cancelled, joined, and passed to OnDrop before returning.
func RunRankedWindow[R any](ctx context.Context, cfg RankedWindowConfig[R]) RankedWindowOutcome[R] {
	limit := cfg.Count
	if limit <= 0 {
		return RankedWindowOutcome[R]{Winner: -1}
	}
	if err := ctx.Err(); err != nil {
		return RankedWindowOutcome[R]{Winner: -1, Err: err}
	}
	width := cfg.Width
	if width <= 0 {
		width = 2
	}
	wideWidth := cfg.WideWidth
	if wideWidth <= 0 {
		wideWidth = 4
	}
	grace := cfg.Grace
	if grace <= 0 {
		grace = rankedSourceGrace
	}

	workCtx, cancelWork := context.WithCancel(ctx)
	var wg sync.WaitGroup
	results := make(chan rankedItem[R], limit)
	launchedAt := make([]time.Time, limit)
	startedAt := make([]time.Time, limit)
	graceFrom := make([]time.Time, limit)
	readyAt := make([]time.Time, limit)
	done := make([]*R, limit)
	skipped := make([]bool, limit)
	readyNoted := make([]bool, limit)
	var dropped []rankedItem[R]
	winner, firstReady := -1, -1

	defer func() {
		cancelWork()
		wg.Wait()
		if cfg.OnDrop == nil {
			return
		}
		for _, item := range dropped {
			if item.index != winner {
				cfg.OnDrop(item.index, item.res, false)
			}
		}
		for {
			select {
			case item := <-results:
				if item.index != winner {
					cfg.OnDrop(item.index, item.res, false)
				}
			default:
				goto doneDrain
			}
		}
	doneDrain:
		for i, r := range done {
			if r != nil && i != winner {
				cfg.OnDrop(i, *r, true)
			}
		}
	}()

	next, inflight, confirmed, failed := 0, 0, 0, 0
	equiv := func(lead, other int) bool {
		return cfg.Equivalent == nil || cfg.Equivalent(lead, other)
	}
	launch := func() {
		i := next
		next++
		inflight++
		now := time.Now()
		launchedAt[i] = now
		if cfg.AdjustStart != nil {
			now = cfg.AdjustStart(i, now)
		}
		startedAt[i] = now
		graceFrom[i] = now
		if cfg.GraceStart != nil {
			if gs := cfg.GraceStart(i); !gs.IsZero() && gs.Before(now) {
				graceFrom[i] = gs
			}
		}
		if cfg.OnLaunch != nil {
			cfg.OnLaunch(i)
		}
		finalWave := i >= limit-width
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- rankedItem[R]{index: i, res: cfg.Run(workCtx, i, finalWave)}
		}()
	}
	graceOf := func(lead, other int) time.Duration {
		if cfg.GraceFor != nil {
			if g := cfg.GraceFor(lead, other); g > 0 {
				return g
			}
		}
		return grace
	}
	// stalled reports whether the lead is still running past its grace, so that
	// a healthy equivalent backup would already be allowed to win.
	stalled := func(lead int) bool {
		return lead < next && !skipped[lead] && done[lead] == nil && time.Since(startedAt[lead]) >= grace
	}
	// capacity is how many checks may run before candidate next starts. Extra
	// slots only ever go to a candidate that could overtake the lead: one while
	// the lead is stalled, up to wideWidth once confirmed failures show leading
	// candidates are dead.
	capacity := func(lead int) int {
		switch {
		case lead >= limit || !equiv(lead, next):
			return width
		case confirmed >= 2:
			return wideWidth
		case stalled(lead):
			return min(width+1, max(width, wideWidth))
		}
		return width
	}
	// hedgeAt is when a held-back candidate may start; zero when none is waiting.
	var hedgeAt time.Time
	hedgeDue := func(i int) bool {
		if inflight != 1 || failed > 0 || cfg.SpendsGrab == nil || !cfg.SpendsGrab(i) {
			return true
		}
		var youngest time.Time
		for j := 0; j < next; j++ {
			if !skipped[j] && done[j] == nil && startedAt[j].After(youngest) {
				youngest = startedAt[j]
			}
		}
		delay := defaultHealthHedgeDelay
		if cfg.HedgeDelay != nil {
			if d := cfg.HedgeDelay(i); d > 0 {
				delay = d
			}
		}
		at := youngest.Add(delay)
		if time.Now().Before(at) {
			if hedgeAt.IsZero() || at.Before(hedgeAt) {
				hedgeAt = at
			}
			return false
		}
		return true
	}
	fill := func(lead *int) {
		hedgeAt = time.Time{}
		// Once a healthy backup is ready, wait for the lead or its grace period
		// instead of spending more calls.
		for i := *lead; i < next; i++ {
			if r := done[i]; r != nil && cfg.Succeeded(*r) {
				return
			}
		}
		for next < limit {
			if cfg.BeforeLaunch != nil {
				leadStarted := time.Time{}
				leadDone := true
				if *lead < next {
					leadStarted = startedAt[*lead]
					leadDone = skipped[*lead] || done[*lead] != nil
				}
				act, holdUntil := cfg.BeforeLaunch(*lead, next, inflight, leadStarted, leadDone)
				switch act {
				case LaunchSkip:
					skipped[next] = true
					next++
					for *lead < next && skipped[*lead] {
						*lead++
					}
					continue
				case LaunchHold:
					if !holdUntil.IsZero() && (hedgeAt.IsZero() || holdUntil.Before(hedgeAt)) {
						hedgeAt = holdUntil
					}
					return
				}
			}
			if inflight >= capacity(*lead) {
				return
			}
			if !hedgeDue(next) {
				return
			}
			launch()
		}
	}
	record := func(item rankedItem[R]) {
		inflight--
		res := item.res
		done[item.index] = &res
		succeeded := cfg.Succeeded(res)
		if succeeded && firstReady < 0 && cfg.FirstReady != nil && cfg.FirstReady(item.index) {
			firstReady = item.index
			cancelWork()
		}
		if cfg.OnResult != nil {
			cfg.OnResult(item.index, res)
		}
		if succeeded {
			readyAt[item.index] = time.Now()
			return
		}
		if cfg.IgnoreFailure != nil && cfg.IgnoreFailure(res) {
			return
		}
		failed++
		if cfg.ConfirmedFailure != nil && cfg.ConfirmedFailure(res) {
			confirmed++
		}
	}

	lead := 0
	fill(&lead)
	if lead >= limit {
		return RankedWindowOutcome[R]{Winner: -1, Lead: lead}
	}
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		// Consume completed checks before choosing an alternative, so a
		// buffered preferred result wins even when the grace timer also fires.
	drain:
		for {
			select {
			case item := <-results:
				if ctx.Err() != nil {
					dropped = append(dropped, item)
					return RankedWindowOutcome[R]{Winner: -1, Lead: lead, Err: ctx.Err()}
				}
				record(item)
			default:
				break drain
			}
		}
		if ctx.Err() != nil {
			return RankedWindowOutcome[R]{Winner: -1, Lead: lead, Err: ctx.Err()}
		}
		if firstReady >= 0 {
			winner = firstReady
			return RankedWindowOutcome[R]{Winner: winner, Lead: lead, Result: *done[winner], Immediate: true}
		}
		// Settle everything already known, in rank order.
		for lead < limit && (skipped[lead] || done[lead] != nil) {
			if !skipped[lead] && cfg.Succeeded(*done[lead]) {
				winner = lead
				out := RankedWindowOutcome[R]{Winner: lead, Lead: lead, Result: *done[lead], LeadAge: time.Since(graceFrom[lead])}
				for k := lead + 1; k < limit; k++ {
					if !readyAt[k].IsZero() {
						out.Waited = max(out.Waited, time.Since(readyAt[k]))
					}
				}
				return out
			}
			lead++
		}
		if lead >= limit {
			break
		}
		fill(&lead)
		if lead >= limit {
			break
		}
		if inflight == 0 && lead >= next {
			break
		}
		// A healthy later candidate may overtake a lead still running.
		age := time.Since(startedAt[lead])
		// The overtake grace may count from an earlier origin (GraceStart),
		// and a healthy equivalent backup may cap what is left (ReadyCap).
		graceAge := time.Since(graceFrom[lead])
		readyCap := time.Duration(0)
		if cfg.ReadyCap != nil {
			readyCap = cfg.ReadyCap(lead)
		}
		var wait time.Duration = -1
		for k := lead + 1; k < next; k++ {
			r := done[k]
			if r == nil || !cfg.Succeeded(*r) {
				continue
			}
			var deadline time.Time
			if cfg.BackupDeadline != nil {
				deadline = cfg.BackupDeadline(lead, k, *r, launchedAt[lead], readyAt[k])
			}
			switch {
			case !deadline.IsZero():
				left := time.Until(deadline)
				if left <= 0 {
					winner = k
					return RankedWindowOutcome[R]{Winner: k, Lead: lead, Result: *r, LeadAge: graceAge,
						Waited: time.Since(readyAt[k]), Capped: true}
				}
				if wait < 0 || left < wait {
					wait = left
				}
			case cfg.ImmediateOvertake != nil && cfg.ImmediateOvertake(lead, k):
				winner = k
				return RankedWindowOutcome[R]{Winner: k, Lead: lead, Result: *r, LeadAge: graceAge, Waited: time.Since(readyAt[k]), Immediate: true}
			case equiv(lead, k):
				pairAge, pairCap := graceAge, readyCap
				if cfg.EarlyEquivalent != nil && !cfg.EarlyEquivalent(lead, k) {
					pairAge, pairCap = age, 0
				}
				pairGrace := graceOf(lead, k)
				left := pairGrace - pairAge
				capped := false
				if pairCap > 0 {
					if capLeft := pairCap - time.Since(readyAt[k]); capLeft < left {
						left, capped = capLeft, true
					}
				}
				if left <= 0 {
					winner = k
					return RankedWindowOutcome[R]{Winner: k, Lead: lead, Result: *r, LeadAge: pairAge, Waited: time.Since(readyAt[k]),
						Early: age < pairGrace, Capped: capped}
				}
				if wait < 0 || left < wait {
					wait = left
				}
			}
			if cfg.OnReadyWaiting != nil && !readyNoted[k] {
				readyNoted[k] = true
				cfg.OnReadyWaiting(lead, k, *r)
			}
			if cfg.PreferHigherReady {
				break
			}
		}
		// Wake when the lead's grace ends if an equivalent backup could then
		// take its slot.
		if lead < next && !skipped[lead] && done[lead] == nil && next < limit && inflight == width && equiv(lead, next) {
			if left := grace - age; left > 0 && (wait < 0 || left < wait) {
				wait = left
			}
		}
		if !hedgeAt.IsZero() {
			if left := max(time.Until(hedgeAt), time.Millisecond); wait < 0 || left < wait {
				wait = left
			}
		}
		var tick <-chan time.Time
		if wait >= 0 {
			timer.Reset(wait)
			tick = timer.C
		}
		select {
		case item := <-results:
			if ctx.Err() != nil {
				dropped = append(dropped, item)
				return RankedWindowOutcome[R]{Winner: -1, Lead: lead, Err: ctx.Err()}
			}
			record(item)
		case <-tick:
		case <-ctx.Done():
			return RankedWindowOutcome[R]{Winner: -1, Lead: lead, Err: ctx.Err()}
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}
	return RankedWindowOutcome[R]{Winner: -1, Lead: lead}
}

// coldPlay reports whether this is a viewer's automatic source selection.
func coldPlay(ctx context.Context) bool {
	return core.PlaybackAudioSearch(ctx) == nil && viewerAutoPlay(ctx)
}

// languagePlay is coldPlay for a viewer who prefers an audio language, until
// a copy without that language made the search count its attempts.
func languagePlay(ctx context.Context) bool {
	search := core.PlaybackAudioSearch(ctx)
	return search != nil && search.Remaining() < 0 && viewerAutoPlay(ctx)
}

func viewerAutoPlay(ctx context.Context) bool {
	_, auto := equivalentGraceFrom(ctx)
	return auto && core.ExplicitPlay(ctx) && playbackSearch(ctx) &&
		!core.IsSpeculative(ctx) && !core.SpeculativeIndexerWork(ctx) && !core.IsBackgroundCheck(ctx) &&
		!core.DiscNavigation(ctx) && !channelAvailabilityCheck(ctx)
}

// validateRanked validates candidates in rank order with a sliding window
// powered by RunRankedWindow.
func (s *Service) validateRanked(ctx context.Context, cands []candidate, tr *Trace) (int, []byte, error) {
	return s.validateRankedFrom(ctx, cands, 0, tr)
}

// validateRankedFrom leaves out the first candidates, which the caller
// checked one at a time. As those failed, the next ones start together. Only
// Usenet copies of one quality do. A lower quality still waits until the
// better ones are settled, and debrid and local sources open one at a time.
func (s *Service) validateRankedFrom(ctx context.Context, cands []candidate, from int, tr *Trace) (int, []byte, error) {
	defer core.SourceSelectionStage(ctx, "release_validation")()
	ctx, cancelBudget := validationContext(ctx, cands)
	defer cancelBudget()
	attempts, _ := ctx.Value(healthAttemptsKey{}).(*atomic.Int64)
	if from == 0 || attempts == nil {
		attempts = &atomic.Int64{}
		ctx = context.WithValue(ctx, healthAttemptsKey{}, attempts)
	}
	if len(cands) == 1 && len(cands[0].fallbacks) > 0 && !cands[0].verified && !cands[0].rel.OpensOnDemand() {
		ctx = context.WithValue(ctx, singleGroupHedgeKey{}, true)
	}
	margin := s.resolverCfg().SourceScoreMargin
	if margin <= 0 {
		margin = defaultSourceScoreMargin
	}
	width, wideWidth := 2, 4
	cold := coldPlay(ctx)
	boundDebrid := cold && !s.resolverCfg().SourceAlwaysFirst
	var places *checkPlaces
	if cold || from > 0 {
		width = coldPlayCheckWidth(s.resolverCfg().HealthRace)
		wideWidth = width
	}
	if from > 0 {
		places = newCheckPlaces(ctx, width)
		ctx = withCheckPlaces(ctx, places)
	}
	limit := len(cands)
	if core.IsSpeculative(ctx) {
		limit = min(limit, maxHealthAttempts)
	}
	budgetHit := false
	var transient error
	// An unattended search stops at the first on-demand candidate.
	foregroundOnly := false

	pending := false
	// Opening prefetches of healthy backups held behind the lead's grace; a
	// backup that does not win has its prefetch cancelled.
	readyWarm := map[int]context.CancelFunc{}

	// On a viewer's Auto Play a healthy equivalent backup waits less: see
	// equivalentGraceKey. Anything else keeps the grace from the lead's start.
	graceOrigin, shortGrace := equivalentGraceFrom(ctx)
	var graceStart func(int) time.Time
	var readyCap func(int) time.Duration
	var early func(lead, other int) bool
	if shortGrace {
		if !cold {
			graceStart = func(int) time.Time { return graceOrigin }
		}
		readyCap = func(lead int) time.Duration { return s.healthHedgeDelay(cands[lead].rel) }
		early = func(lead, other int) bool { return earlyEquivalent(cands[lead], cands[other]) }
	}
	windowStart := time.Now()
	isBudgetSkip := func(v validation) bool {
		return errors.Is(v.err, errHealthBudget) && !v.healthChecked && len(v.nzb) == 0 && v.promoted == nil && len(v.fallbacks) == 0
	}

	// Reserve lead checks in rank order before their goroutines begin.
	claimed := make([]bool, limit)
	outcome := RunRankedWindow(ctx, RankedWindowConfig[validation]{
		Count:             limit,
		Width:             width,
		WideWidth:         wideWidth,
		Grace:             rankedSourceGrace,
		PreferHigherReady: cold || from > 0,
		OnLaunch: func(i int) {
			claimed[i] = claimHealthAttempt(ctx)
			places.enter(i == limit-1)
		},
		Run: func(workCtx context.Context, i int, finalWave bool) validation {
			defer places.leave()
			if !claimed[i] {
				return validation{index: i, err: errHealthBudget, budgetExhausted: true}
			}
			if cold {
				workCtx = context.WithValue(workCtx, verifyPreparedAutoKey{}, true)
			}
			return s.runValidation(workCtx, cands[i], i, finalWave)
		},
		Succeeded: func(v validation) bool {
			return v.healthy && v.err == nil
		},
		IgnoreFailure: isBudgetSkip,
		ConfirmedFailure: func(v validation) bool {
			return v.err == nil || permanentFailure(v.err) || errors.Is(v.err, core.ErrReleaseIdentity) || errors.Is(v.err, core.ErrBudgetExhausted)
		},
		Equivalent: func(lead, other int) bool {
			return graceHedge(ctx, cands[lead], cands[other], margin)
		},
		ImmediateOvertake: func(lead, other int) bool {
			if s.preferredIPTV(cands[lead].rel) {
				return false
			}
			if cold {
				return equivalentHedge(cands[lead], cands[other], margin) && earlyEquivalent(cands[lead], cands[other])
			}
			return s.immediateCachedHedge(cands[lead], cands[other], margin)
		},
		BackupDeadline: func(lead, other int, v validation, leadLaunched, readyAt time.Time) time.Time {
			backup := cands[other]
			if v.promoted != nil {
				backup = *v.promoted
			}
			if !boundDebrid || !(v.healthChecked || v.healthCached) || !debridHasHealthyUsenetBackup(cands[lead], backup, margin) {
				if graceHedge(ctx, cands[lead], backup, margin) {
					return time.Time{}
				}
				leadStarted := leadLaunched
				if check := cands[lead].prepared; check != nil && !check.started.IsZero() && check.started.Before(leadStarted) {
					leadStarted = check.started
				}
				return playStartHedge(ctx, cands[lead], backup, leadStarted)
			}
			if check := cands[other].prepared; check != nil && v.promoted == nil {
				select {
				case <-check.done:
					if check.result.healthy && check.result.err == nil && !check.finished.IsZero() {
						readyAt = check.finished
					}
				default:
				}
			}
			if leadLaunched.After(readyAt) {
				readyAt = leadLaunched
			}
			return readyAt.Add(debridHealthyGrace)
		},
		SpendsGrab: func(i int) bool {
			return from == 0 && (!cold || cands[i].prepared == nil) && spendsGrab(cands[i].rel)
		},
		HedgeDelay: func(i int) time.Duration {
			if cold {
				return coldPlayGrabDelay
			}
			return s.healthHedgeDelay(cands[i].rel)
		},
		AdjustStart: func(i int, now time.Time) time.Time {
			if prepared := cands[i].prepared; prepared != nil && !prepared.started.IsZero() {
				// Discovery already spent part (or all) of this source's grace.
				// Reusing the check must not restart that grace period.
				now = prepared.started
			}
			if gs := cands[i].graceStart; !gs.IsZero() && gs.Before(now) {
				// Descriptor discovery for this source overran the grace while
				// an equivalent was already healthy; that time counts too.
				now = gs
			}
			return now
		},
		GraceStart:      graceStart,
		ReadyCap:        readyCap,
		EarlyEquivalent: early,
		BeforeLaunch: func(lead, next, inflight int, leadStarted time.Time, leadDone bool) (LaunchAction, time.Time) {
			if next < from {
				return LaunchSkip, time.Time{}
			}
			if from > 0 && inflight > 0 && !ownQuality(cands[next-1], cands[next]) {
				places.lend()
				return LaunchHold, time.Time{}
			}
			// A verified or on-demand lead runs alone: reusing a known working
			// release must not start speculative downloads, and each on-demand
			// open makes an add-on fetch a release.
			if pending || next > lead && lead < limit && (cands[lead].verified || cands[lead].rel.OpensOnDemand() || cands[lead].keys.addonOrder > 0) && !leadDone {
				return LaunchHold, time.Time{}
			}
			if cands[next].rel.OpensOnDemand() {
				if !core.OnDemandAllowedAt(ctx, cands[next].rel, next) {
					foregroundOnly = true
					return LaunchHold, time.Time{}
				}
				if inflight > 0 {
					return LaunchHold, time.Time{}
				}
			}
			if core.IsSpeculative(ctx) && next >= speculativeHealthAttempts {
				budgetHit = true
				return LaunchHold, time.Time{}
			}
			if pastPlayDeadlineWithUnverified(ctx) {
				return LaunchHold, time.Time{}
			}
			if attempts.Load() >= int64(maxHealthAttempts) {
				if inflight > 0 {
					return LaunchHold, time.Time{}
				}
				budgetHit = true
				return LaunchHold, time.Time{}
			}
			return LaunchAllow, time.Time{}
		},
		OnResult: func(i int, v validation) {
			if cands[i].rel.OpensOnDemand() && (errors.Is(v.err, core.ErrPreparing) || errors.Is(v.err, context.Canceled)) {
				pending = true
			}
			if v.budgetExhausted {
				budgetHit = true
			}
			origLeader := cands[i]
			if len(v.fallbacks) > 0 {
				if fterr := s.applyFallbackValidations(ctx, tr, v.fallbacks); fterr != nil && v.promoted == nil {
					transient = errors.Join(transient, fterr)
				}
			}
			if v.promoted != nil {
				lct := &tr.Candidates[origLeader.trace]
				lct.Attempted = true
				lct.Rejected = rejectsCandidate(lct.err)
				if lct.Reason == "" {
					lct.Reason = "health: unhealthy"
				}
				cands[i] = *v.promoted
			} else if v.rel.ID != "" {
				cands[i].rel = v.rel
			}
			if v.promoted == nil {
				noteValidation(ctx, cands[i].rel, v)
			}
			if isBudgetSkip(v) {
				budgetHit = true
				return
			}
			ct := &tr.Candidates[cands[i].trace]
			ct.Attempted = true
			ct.grabAttempted = v.grabAttempted
			ct.FetchDuration = v.fetchDuration
			ct.HealthDuration = v.healthDuration
			ct.stagedHealth = v.stagedHealth
			ct.HealthChecked = v.healthChecked
			if from > 0 {
				ct.reusedVerified = v.healthCached && preparedMatchesRelease(preparedAutoSource(ctx), cands[i].rel)
			}
			ct.Healthy = v.healthy && v.err == nil
			if ct.Healthy {
				return
			}
			ct.Rejected = rejectsCandidate(v.err)
			ct.err = v.err
			if v.err != nil {
				ct.Reason = candidateErrorReason(v.err)
			} else {
				ct.Reason = "health: unhealthy"
			}
			if errors.Is(v.err, core.ErrReleaseIdentity) {
				return
			}
			if v.err != nil && !permanentFailure(v.err) {
				if !errors.Is(v.err, errHealthBudget) {
					transient = errors.Join(transient, v.err)
				}
			} else {
				s.recordFailedValidation(ctx, origLeader.rel, v)
				s.recordReputation(ctx, origLeader.rel.Indexer, false)
			}
		},
		OnReadyWaiting: func(_, ready int, v validation) {
			if series, _ := ctx.Value(savedSeriesKey{}).(*savedSeriesChecks); series != nil {
				series.waiting(ready, v)
			}
			if !playbackSearch(ctx) {
				return
			}
			if cancel := s.prefetchReadyBackup(cands[ready].rel, v.nzb); cancel != nil {
				readyWarm[ready] = cancel
			}
		},
		OnDrop: func(_ int, v validation, recorded bool) {
			if !recorded {
				// Checks cut off by the budget or cancellation may have fetched
				// their NZB; record their outcomes without double-noting checks
				// already passed to OnResult.
				noteDroppedValidation(ctx, cands, v)
			}
		},
	})
	for i, cancel := range readyWarm {
		if i != outcome.Winner {
			cancel()
		}
	}
	s.logRankedDecision(ctx, cands, outcome, shortGrace, time.Since(windowStart))

	if outcome.Err != nil {
		return -1, nil, outcome.Err
	}
	if outcome.Winner >= 0 {
		v := outcome.Result
		if v.index != outcome.Lead {
			ct := &tr.Candidates[cands[v.index].trace]
			ct.Route = strings.TrimPrefix(strings.TrimSpace(ct.Route+"; healthy equivalent backup after preferred source exceeded grace"), "; ")
			tr.Candidates[cands[outcome.Lead].trace].Attempted = true
		}
		s.noteWinner(ctx, cands[v.index], v)
		return v.index, v.nzb, nil
	}
	if foregroundOnly {
		return -1, nil, errors.Join(transient, errOnDemandForeground)
	}
	if transient == nil && (budgetHit || len(cands) > limit || (core.IsSpeculative(ctx) && len(cands) > speculativeHealthAttempts)) {
		return -1, nil, errHealthBudget
	}
	return -1, nil, transient
}

// noteWinner remembers what the check of a chosen candidate showed.
func (s *Service) noteWinner(ctx context.Context, c candidate, v validation) {
	if v.healthChecked && !v.healthCached && v.stagedHealth == nil {
		s.markVerifiedKeys(ctx, s.allVerificationKeys(c.rel, v.extraContentKeys...))
		s.noteStartup(c.rel, max(v.fetchDuration+v.healthDuration, time.Microsecond))
	}
	s.recordReputation(ctx, c.rel.Indexer, true)
}

// logRankedDecision logs how the ranked window decided, with its timing:
// no titles, names or links, only ranks, scores, protocols and durations.
func (s *Service) logRankedDecision(ctx context.Context, cands []candidate, out RankedWindowOutcome[validation], shortGrace bool, elapsed time.Duration) {
	if s.log == nil || ctx.Err() != nil && out.Winner < 0 {
		return
	}
	attrs := []any{
		"winner_rank", out.Winner, "lead_rank", out.Lead,
		"elapsed_ms", elapsed.Milliseconds(),
		"short_grace", shortGrace,
	}
	if out.Winner >= 0 && out.Lead >= 0 && out.Lead < len(cands) && out.Winner < len(cands) {
		lead, win := cands[out.Lead], cands[out.Winner]
		capMS := int64(0)
		if shortGrace {
			capMS = s.healthHedgeDelay(lead.rel).Milliseconds()
		}
		attrs = append(attrs,
			"backup_won", out.Winner != out.Lead,
			"backup_won_early", out.Early,
			"immediate", out.Immediate,
			"capped", out.Capped,
			"grace_ms", out.Waited.Milliseconds(),
			"lead_grace_age_ms", out.LeadAge.Milliseconds(),
			"grace_full_ms", rankedSourceGrace.Milliseconds(),
			"cap_ms", capMS,
			"rank_gap", out.Winner-out.Lead,
			"score_gap", lead.rel.Score-win.rel.Score,
			"lead_protocol", protocolOf(lead.rel),
			"winner_protocol", protocolOf(win.rel),
		)
	}
	s.log.Info("resolver: ranked source decision", attrs...)
}
