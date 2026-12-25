package state

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

type watchActionKind string

const (
	watchProgress   watchActionKind = "progress"
	watchScrobble   watchActionKind = "scrobble"
	watchUnscrobble watchActionKind = "unscrobble"
	watchTouch      watchActionKind = "touch" // the show and season above a mark in Plex
)

// progressWrite is one watch action. before links to the earlier actions
// that must survive when the queue coalesces positions for this item.
type progressWrite struct {
	kind             watchActionKind
	offset, duration time.Duration
	state            string
	timelineState    string
	at               time.Time
	membershipSeq    uint64
	before           *progressWrite
	origin           Origin
	attribution      store.QueryAttribution
	skipResume       bool
	discAuthored     bool
	publishLocalMark bool
	plexTree         bool // a mark from Plex, whose history lists films only
	offline          *frontend.OfflineProgress
	offlineResult    *frontend.TimelinePersistenceResult
}

func (w progressWrite) explicit() bool {
	return strings.HasPrefix(w.state, "explicit-")
}

func (w progressWrite) completes() bool {
	if w.explicit() {
		return w.state == "explicit-complete" || w.state == "explicit-offline-complete"
	}
	return w.state != "progress" && ReachedWatchedThreshold(w.offset, w.duration)
}

func (w progressWrite) resumes(resumeAfter time.Duration) bool {
	if w.explicit() {
		return w.state == "explicit-resume" || w.state == "explicit-begin"
	}
	if w.state == "progress" {
		return core.ResumeEligible(w.offset, 0, resumeAfter, true)
	}
	return w.offset > 0 && !w.completes() && (w.origin.StartOver || !notStartedWith(w.offset, w.duration, resumeAfter))
}

func mergeProgress(old, w progressWrite, resumeAfter time.Duration) progressWrite {
	w.before = old.before
	if !w.manual() && w.state != "progress" && w.duration <= 0 {
		w.duration = old.duration
	}
	// Keep the last active position before a completion. Replaying only the
	// completion would see the preceding viewing's counted latch.
	if old.manual() || w.manual() ||
		old.completes() && (!w.completes() || w.state == "explicit-offline-complete") ||
		old.resumes(resumeAfter) && !w.resumes(resumeAfter) {
		w.before = &old
	}
	if w.before != nil && !w.at.After(w.before.at) {
		// Retained actions need distinct timestamps for replay.
		w.at = w.before.at.Add(time.Nanosecond)
	}
	return w
}

func (w progressWrite) stopped() bool {
	return w.state == "stopped" || w.timelineState == "stopped"
}

func (w progressWrite) manual() bool {
	return w.kind == watchScrobble || w.kind == watchUnscrobble ||
		w.state == "explicit-offline-complete" || w.state == "explicit-offline-clear"
}

func (w progressWrite) terminal() bool {
	return w.manual() || w.completes() || w.stopped()
}

// Different known surfaces, devices, clients or sessions identify a handoff.
// Missing IDs alone cannot establish a new viewing after a playback stop.
func differentViewing(a, b Origin) bool {
	return a.Surface != "" && b.Surface != "" && a.Surface != b.Surface ||
		a.DeviceID != 0 && b.DeviceID != 0 && a.DeviceID != b.DeviceID ||
		a.ClientID != "" && b.ClientID != "" && a.ClientID != b.ClientID ||
		a.SessionID != "" && b.SessionID != "" && a.SessionID != b.SessionID
}

func identifiedViewing(o Origin) bool {
	return o.ClientID != "" || o.DeviceID != 0 || o.SessionID != ""
}

// SameViewing identifies reports with a shared playback identifier and no
// conflicting known identifiers.
func SameViewing(a, b Origin) bool {
	return !differentViewing(a, b) && (a.SessionID != "" && a.SessionID == b.SessionID ||
		a.ClientID != "" && a.ClientID == b.ClientID ||
		a.DeviceID != 0 && a.DeviceID == b.DeviceID)
}

// PlaybackOutcome classifies live reports and offline playback observations
// independently of whether they changed the stored watch state.
func (ev Event) PlaybackOutcome() (completed, stopped, observed bool) {
	if ev.Imported || ev.Account || !ev.Key.Valid() {
		return false, false, false
	}
	switch ev.Kind {
	case EventProgress, EventPlayback, EventCompleted:
	default:
		return false, false, false
	}
	completed = ev.Completed || ev.Kind == EventCompleted
	stopped = ev.State == "stopped"
	// Reading providers report a fractional position without a media
	// offset, duration, or timeline status.
	reading := ev.Kind == EventProgress && ev.Key.Kind() == core.KindLocal &&
		ev.State == "" && !ev.HasOffset && ev.Duration == 0 && ev.Fraction > 0
	observed = completed || stopped || ev.State == "playing" || ev.State == "paused" || ev.State == "buffering" || reading
	return
}

func terminalOrigin(w progressWrite) Origin {
	if !w.manual() || w.origin.SessionID != "" {
		return w.origin
	}
	for p := w.before; p != nil; p = p.before {
		if !p.manual() && identifiedViewing(p.origin) && !differentViewing(w.origin, p.origin) {
			return p.origin
		}
	}
	return w.origin
}

func mergePendingWatch(old, w progressWrite, resumeAfter time.Duration) (progressWrite, bool) {
	if w.kind == watchTouch {
		// It adds the time of the last view to whatever was marked before.
		if !w.at.After(old.at) {
			w.at = old.at.Add(time.Nanosecond)
		}
		w.before = &old
		if old.kind == watchTouch {
			w.before = old.before
		}
		return w, true
	}
	if !w.manual() && w.state != "progress" && w.duration <= 0 {
		w.duration = old.duration
	}
	if !w.manual() {
		previousOrigin := terminalOrigin(old)
		newViewing := differentViewing(previousOrigin, w.origin)
		if old.terminal() && !newViewing {
			// A manual action with no playback identity can be followed by
			// a report from an identified client.
			anonymousMark := old.manual() && !identifiedViewing(previousOrigin) && identifiedViewing(w.origin)
			// Plex's session-local crossing policy recognizes rewatches even
			// when a client reuses its playback ID without sending a stop.
			plexRewatch := old.explicit() && w.explicit() && !old.manual() && !old.stopped()
			if !anonymousMark && !plexRewatch &&
				(old.manual() || !w.completes() && (old.completes() || !w.stopped())) {
				return old, false
			}
		}
		// Once a handoff is queued, suppress late beats from an earlier
		// terminal viewing even though the head is now active.
		if differentViewing(old.origin, w.origin) {
			for p := old.before; p != nil; p = p.before {
				if p.terminal() {
					previousOrigin := terminalOrigin(*p)
					if SameViewing(previousOrigin, w.origin) {
						return old, false
					}
				}
			}
		}
	}
	merged := mergeProgress(old, w, resumeAfter)
	// The previous pending head may already be flushing, even if it was
	// coalesced away. Give the new head a distinct replay timestamp.
	if !merged.at.After(old.at) {
		merged.at = old.at.Add(time.Nanosecond)
	}
	if old.terminal() && !w.manual() && differentViewing(terminalOrigin(old), w.origin) {
		merged.before = &old
	}
	return merged, true
}

// watchActions returns the uncommitted suffix, newest first. Callers walk it
// backwards so each action sees the row left by its predecessor.
func watchActions(w *progressWrite, after time.Time) []*progressWrite {
	var actions []*progressWrite
	for ; w != nil && (after.IsZero() || w.at.After(after)); w = w.before {
		actions = append(actions, w)
	}
	return actions
}

func overlayPending(ws core.WatchStatus, w pendingWrite, counted bool, watchAt time.Time, resumeAfter time.Duration) core.WatchStatus {
	return overlayWatchActions(row{ws: ws, counted: counted, watchAt: watchAt}, w, resumeAfter)
}

func overlayWatchActions(cur row, w pendingWrite, resumeAfter time.Duration) core.WatchStatus {
	w.progress.kind = w.kind
	actions := watchActions(&w.progress, cur.watchAt)
	for i := len(actions) - 1; i >= 0; i-- {
		action := actions[i]
		reduceWatchAction(&cur, *action, action.at, resumeAfter)
	}
	return cur.ws
}

type watchEffect struct {
	applied   bool
	completed bool
	started   bool
	offset    time.Duration
	fraction  float64
}

type watchTransition uint8

const (
	beginWatch watchTransition = iota
	completeWatch
	unwatch
)

// applyWatchTransition keeps the saved position, count and completion latch
// together. Callers choose the transition, count and history policy.
func applyWatchTransition(cur *row, transition watchTransition, offset time.Duration, count int) {
	switch transition {
	case beginWatch:
		cur.counted = false
		cur.ws.ViewOffset = offset
	case completeWatch:
		cur.counted = true
		cur.ws.ViewOffset = 0
		cur.ws.ViewCount = count
	case unwatch:
		cur.counted = false
		cur.ws.ViewOffset = 0
		cur.ws.ViewCount = 0
	}
}

// reduceWatchAction changes the watch row only. Persistence owns history,
// receipts, and events.
func reduceWatchAction(cur *row, w progressWrite, now time.Time, resumeAfter time.Duration) watchEffect {
	completed := false
	switch w.kind {
	case watchScrobble:
		applyWatchTransition(cur, completeWatch, 0, cur.ws.ViewCount+1)
		cur.ws.LastViewedAt = now
		cur.recordReadingAction(now)
		if r := cur.ws.Reading; r != nil {
			reading := *r
			reading.Fraction = 1
			reading.ObservedAt = now
			reading.UpdatedAt = now
			cur.ws.Reading = &reading
		}
	case watchTouch:
		cur.ws.LastViewedAt = now
	case watchUnscrobble:
		applyWatchTransition(cur, unwatch, 0, 0)
		if w.plexTree {
			cur.ws.LastViewedAt = time.Time{}
		}
		cur.ws.Reading = nil
		cur.recordReadingAction(now)
	default:
		if !w.explicit() && w.state != "progress" {
			return reduceTimelineAction(cur, w, now, resumeAfter)
		}
		if w.state == "progress" {
			if !core.ResumeEligible(w.offset, 0, resumeAfter, true) {
				return watchEffect{}
			}
			cur.ws.ViewOffset = resumeOffset(w)
			cur.ws.LastViewedAt = now
		} else {
			if w.duration > 0 {
				cur.ws.Duration = w.duration
			}
			switch w.state {
			case "explicit-begin":
				applyWatchTransition(cur, beginWatch, cur.ws.ViewOffset, 0)
			case "explicit-resume":
				applyWatchTransition(cur, beginWatch, resumeOffset(w), 0)
				cur.ws.LastViewedAt = now
			case "explicit-complete", "explicit-offline-complete":
				completed = !cur.counted || w.state == "explicit-offline-complete"
				count := cur.ws.ViewCount
				if completed {
					count++
				}
				applyWatchTransition(cur, completeWatch, 0, count)
				cur.ws.LastViewedAt = now
			case "explicit-clear":
				cur.ws.ViewOffset = 0
			case "explicit-offline-clear":
				applyWatchTransition(cur, unwatch, 0, 0)
			}
		}
	}
	cur.ws.UpdatedAt = now
	cur.watchAt = now
	return watchEffect{applied: true, completed: completed, offset: w.offset}
}

func resumeOffset(w progressWrite) time.Duration {
	if w.skipResume {
		return 0
	}
	return w.offset
}

// An explicit playback ID identifies an inferred listening session. A
// device or client can play the same track repeatedly under one identity.
func listeningSession(o Origin) string {
	if o.SessionID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(string(o.Surface) + "\x00" + o.SessionID))
	return hex.EncodeToString(sum[:])
}

// Keep recent completions on the watch row so repeated stops remain
// idempotent across buffering, concurrent writes and node restarts.
func countListeningCompletion(cur *row, session string) bool {
	const recentSessions = 32
	entry := session + ","
	if strings.Contains(cur.listeningCompletions, entry) {
		return false
	}
	cur.listeningCompletions = entry + cur.listeningCompletions
	cur.listeningCompletions = cur.listeningCompletions[:min(len(cur.listeningCompletions), recentSessions*len(entry))]
	return true
}

func reduceTimelineAction(cur *row, w progressWrite, now time.Time, resumeAfter time.Duration) watchEffect {
	if w.duration > 0 {
		cur.ws.Duration = w.duration
	}
	offset := w.offset
	if cur.ws.Duration > 0 && offset > cur.ws.Duration {
		offset = cur.ws.Duration
	}
	frac := 0.0
	if cur.ws.Duration > 0 {
		frac = float64(offset) / float64(cur.ws.Duration)
	}
	completed, started := false, false
	var session string
	if w.skipResume && w.offline == nil {
		session = listeningSession(w.origin)
	}
	explicitCompletion := w.offline != nil && w.offline.ExplicitCompletion
	switch {
	case (w.offline != nil && w.offline.Played) || !explicitCompletion && ReachedWatchedThreshold(offset, cur.ws.Duration):
		completed = (w.offline != nil && cur.ws.ViewCount == 0) || (w.offline == nil && !cur.counted)
		if session != "" {
			completed = countListeningCompletion(cur, session)
		}
		count := cur.ws.ViewCount
		if completed {
			count++
		}
		applyWatchTransition(cur, completeWatch, 0, count)
	case w.offline != nil && cur.ws.ViewCount > 0:
		// A delayed partial viewing cannot undo a completed viewing.
	case w.origin.StartOver && !w.skipResume && w.offline == nil:
		started = offset > 0 && cur.ws.ViewOffset == 0 && !cur.counted && w.state != "stopped"
		applyWatchTransition(cur, beginWatch, offset, 0)
	case (!explicitCompletion || offset == 0) && notStartedWith(offset, cur.ws.Duration, resumeAfter),
		offset == 0 && cur.ws.ViewOffset > 0:
		// Not really started, or back at zero over a saved position. A first
		// start at zero with an unknown duration still begins a viewing.
		live := w.offline == nil && (w.discAuthored || w.origin.Surface != "" || w.timelineState != "")
		if live && !w.skipResume && cur.ws.ViewOffset > 0 {
			// A short restart keeps the saved position and its recency. A
			// late stop for an older episode must not move it ahead of the
			// episode the viewer has progressed to.
			cur.watchAt = now
			return watchEffect{applied: true, offset: offset, fraction: frac}
		}
		// A standalone update can still clear the saved position.
		cur.ws.ViewOffset = 0
	default:
		started = !w.skipResume && cur.ws.ViewOffset == 0 && !cur.counted && w.state != "stopped"
		resume := offset
		if w.skipResume {
			resume = 0
		}
		if session == "" {
			applyWatchTransition(cur, beginWatch, resume, 0)
		} else {
			cur.ws.ViewOffset = resume
		}
	}
	cur.ws.LastViewedAt = now
	if w.offline == nil || now.After(cur.ws.UpdatedAt) {
		cur.ws.UpdatedAt = now
	}
	cur.watchAt = now

	return watchEffect{applied: true, offset: offset, fraction: frac, completed: completed, started: started}
}

type watchReplayKey struct{}

func watchWriteStale(ctx context.Context, at, stored time.Time) bool {
	replay, _ := ctx.Value(watchReplayKey{}).(bool)
	return at.Before(stored) || (replay && at.Equal(stored))
}

// foldPendingWatchLocked commits only the requested items, before their next
// synchronous action. Each predecessor keeps its own history, origin and
// journal entries, including when the next action is rejected.
func (s *State) foldPendingWatchLocked(ctx context.Context, user int64, keys []core.RatingKey) ([]Event, time.Time, error) {
	if s.pending == nil {
		return nil, time.Time{}, nil
	}
	snapshot := s.pending.snapshot(user, keys)
	var events []Event
	var through time.Time
	for _, key := range keys {
		w, ok := snapshot[key]
		if !ok {
			continue
		}
		delete(snapshot, key)
		k := progressKey{user, key}
		applied, err := s.applyWatchChainLocked(ctx, k, w.progress, true)
		events = append(events, applied...)
		if err != nil {
			return events, through, err
		}
		s.pending.acknowledge(k, w)
		if w.progress.at.After(through) {
			through = w.progress.at
		}
	}
	return events, through, nil
}

func (s *State) applyWatchChain(ctx context.Context, k progressKey, w progressWrite, pending bool) error {
	if err := s.lockWrites(ctx); err != nil {
		return err
	}
	events, err := s.applyWatchChainLocked(ctx, k, w, pending)
	s.unlockWrites()
	s.publishWatchEvents(ctx, events, false)
	return err
}

// applyWatchChainLocked replays retained actions oldest first. The durable
// watch clock makes a partly committed chain safe to retry.
func (s *State) applyWatchChainLocked(ctx context.Context, k progressKey, w progressWrite, pending bool) ([]Event, error) {
	// A receipt belongs only to the newly submitted timeline.
	ctx = context.WithValue(ctx, progressReceiptKey{}, false)
	actions := watchActions(&w, time.Time{})
	var events []Event
	for i := len(actions) - 1; i >= 0; i-- {
		action := *actions[i]
		actx := WithOrigin(ctx, action.origin)
		if pending {
			actx = action.attribution.WithContext(actx)
		}
		if pending || action.explicit() {
			actx = context.WithValue(actx, watchReplayKey{}, true)
		}
		var change rowChange
		switch action.kind {
		case watchScrobble, watchUnscrobble:
			actx = context.WithValue(actx, historyScrobbleKey{}, action.kind == watchScrobble)
			change = s.markChange(actx, k.user, action)
		case watchTouch:
			change = func(cur *row, now time.Time) (bool, bool, []Event) {
				if watchWriteStale(actx, now, cur.watchAt) {
					cur.skipSave = true
					return false, false, nil
				}
				reduceWatchAction(cur, action, now, 0)
				return false, false, nil
			}
		default:
			actx = context.WithValue(actx, historyScrobbleKey{}, false)
			action.skipResume = action.skipResume || s.shouldSkipResume(actx, k.key)
			change = s.progressChange(actx, k.user, k.key, action)
		}
		applied, err := s.writeRowsLocked(actx, k.user, []core.RatingKey{k.key}, action.at.UTC(), change)
		if err != nil {
			return events, err
		}
		events = append(events, applied...)
	}
	return events, nil
}
