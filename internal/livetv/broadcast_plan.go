package livetv

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type programmeSourceState struct {
	excluded      map[core.RatingKey][]string
	recoveryTried map[core.RatingKey]bool
	key           core.RatingKey
	release       string
	reopenedAt    time.Time // when a failed 4K copy was last opened again at once
	tryAgainAfter time.Time // earliest time for one more try after every copy failed
	opens         int       // openings since a copy last played well
	notBefore     time.Time // earliest time for the next opening
	playingSince  time.Time // when the open copy began to play, zero without one
	onAir         bool      // it was opened after its start
	ranOut        time.Time // when a copy of unknown length gave no more pictures: broken off, or the end
	played        bool      // a copy of it gave a picture
	// ended are the copies in a row that ended before the programme's slot.
	ended        map[string]bool
	reducedSince time.Time // when a smaller channel first opened the 4K copy
	reducedOpens int       // how often since then
	smallFirst   bool      // every copy failed once: the smallest comes first
	missing      map[core.RatingKey]missingCopy
}

// missingCopy is a title that had no copy to open, and when to look again.
type missingCopy struct {
	pause time.Duration
	until time.Time
}

const (
	// A programme may be opened this often in quick succession, once for each of
	// its substitutes. Whatever a provider answers, the pauses then grow to 15
	// seconds, and to a minute after about ten minutes without a picture.
	quickProgrammeOpens = 12
	slowProgrammeOpens  = 50
	// A copy that played this long was a good one: the counting starts again.
	programmePlayedWell = 10 * time.Second
	// So long another title waits for one whose line broke off.
	brokenLineWait = 2 * time.Minute
)

// admit counts an opening of the programme and reports whether it may happen now.
func (s *programmeSourceState) admit(start, now time.Time) bool {
	if !s.onAir && !now.Before(start) {
		s.onAir = true
		s.startCounting() // tries before the start don't hold up those on air
	}
	if now.Before(s.notBefore) {
		return false
	}
	s.opens++
	if over := s.opens - quickProgrammeOpens; over >= 0 {
		pause := min(time.Second<<min(over, 4), 15*time.Second)
		if s.opens > slowProgrammeOpens {
			pause = time.Minute
		}
		s.notBefore = now.Add(pause)
	}
	return true
}

// noteEnded counts a copy's word that the title is over, once for each copy, and
// reports whether that is enough: the first one alone may be cut off.
func (s *programmeSourceState) noteEnded(release string) bool {
	if s.ended == nil {
		s.ended = map[string]bool{}
	}
	s.ended[release] = true
	return len(s.ended) > 1
}

// brokeOff reports a file of unknown length that stopped, for as long as it is
// opened again without another title.
func (s *programmeSourceState) brokeOff(now time.Time) bool {
	return s.recoveryTried == nil && now.Sub(s.ranOut) < brokenLineWait
}

func (s *programmeSourceState) startCounting() {
	s.opens, s.notBefore = 0, time.Time{}
}

// withoutCopy reports that no copy of the title gave a picture and that the ones
// there were have failed.
func (s *programmeSourceState) withoutCopy(key core.RatingKey) bool {
	return !s.played && (len(s.excluded[key]) > 0 || s.missing[key].pause > 0)
}

// noCopy notes that nothing of a title could be opened. Each time doubles the
// pause, so that a channel with nothing to show doesn't search all the time.
func (s *programmeSourceState) noCopy(key core.RatingKey, now time.Time) {
	if s.missing == nil {
		s.missing = map[core.RatingKey]missingCopy{}
	}
	pause := min(max(2*s.missing[key].pause, time.Second), programmeCopiesAgain)
	s.missing[key] = missingCopy{pause, now.Add(pause)}
}

// scheduleBroadcastPlanner snapshots the channel recipe and owns bounded
// release exclusions for its currently prepared airings.
type scheduleBroadcastPlanner struct {
	// sourceKbps is the ordinary source limit; it never follows an upgrade.
	sourceKbps int
	// firstKbps is that of the first try at an airing.
	firstKbps int

	toldEnd string // the programme whose early end the channel's plan knows

	sourceMu sync.Mutex
	sources  map[string]*programmeSourceState

	// standby memoizes the look's cached standby clip: the frame loop asks
	// every step, and resolving it re-clones and re-hashes the scene
	// document (about half a core per channel, with 250 ms frame-clock
	// slips on production).
	standbyMu   sync.Mutex
	standbyLook string
	standbyRef  core.ClipRef
	standbyOK   bool
	standbyAt   time.Time

	workerCtx    context.Context
	workerCancel context.CancelFunc
	workerDone   chan struct{}
	requests     chan time.Time
	lastRequest  time.Time
	window       []Programme
	shortAirings map[string]programmeTail
	overlayMu    sync.Mutex
	overlayCards map[string]*programmeOverlays
	overlayBug   *videoOverlay
	joinAt       time.Time
	caps         core.ClientCaps
	s            *Service
	channel      Channel
	user         core.User
	format       transcode.RawFormat
	runner       transcode.ContinuousRunner
	mu           sync.Mutex
}

func (p *scheduleBroadcastPlanner) segmentDuration() time.Duration {
	return p.s.latencyPolicy().SegmentDuration()
}
func (p *scheduleBroadcastPlanner) startupLead() time.Duration {
	return p.s.latencyPolicy().TargetLatency()
}

func (p *scheduleBroadcastPlanner) noteHold(kind string, dur time.Duration) {
	if p.s != nil {
		p.s.noteHoldComplete(p.channel.ID, kind, dur)
	}
}

func (p *scheduleBroadcastPlanner) noteHandoff(key core.RatingKey, offset time.Duration, at time.Time) {
	if p.s == nil || key == 0 {
		return
	}
	wk := warmTarget{channelID: p.channel.ID, key: key, offsetSec: int64(offset / time.Second)}
	p.s.warmMu.Lock()
	warmedAt, ok := p.s.warmed[wk]
	p.s.warmMu.Unlock()
	lead := time.Duration(0)
	if ok && at.After(warmedAt) {
		lead = at.Sub(warmedAt)
	}
	p.s.noteProgrammeHandoff(p.channel.ID, lead)
}

func (p *scheduleBroadcastPlanner) startPlanner(parent context.Context) {
	p.workerCtx, p.workerCancel = context.WithCancel(parent)
	p.requests = make(chan time.Time, 1)
	p.workerDone = make(chan struct{})
	// Seed audience/rating identity and the bounded opening broadcast pod
	// before the encoder can publish its first frame.
	now := time.Now()
	c := p.s.personalChannel(p.workerCtx, p.channel, &p.user)
	if c.Personal != nil {
		p.window, _ = p.s.programmes(p.workerCtx, c, now, now.Add(12*time.Minute))
	} else {
		// Seed the actual broadcast pod, including title moments, before the
		// encoder can publish. Guide rows alone omit these opening elements.
		p.window = p.s.snapshotBroadcastSchedule(p.workerCtx, c, now, now.Add(12*time.Minute), true)
	}
	go p.planWorker()
}
func (p *scheduleBroadcastPlanner) closePlanner() { p.workerCancel(); <-p.workerDone }
func (p *scheduleBroadcastPlanner) planWorker() {
	defer close(p.workerDone)
	for {
		select {
		case <-p.workerCtx.Done():
			return
		case now := <-p.requests:
			c := p.s.personalChannel(p.workerCtx, p.channel, &p.user)
			var ps []Programme
			if c.Personal != nil {
				ps, _ = p.s.programmes(p.workerCtx, c, now, now.Add(12*time.Minute))
				if welcome, ok := p.s.personalWelcome(c, now); ok {
					ps = append([]Programme{welcome}, ps...)
				}
			} else {
				ps = p.s.snapshotBroadcastSchedule(p.workerCtx, c, now, now.Add(12*time.Minute), true)
			}
			for i := range ps {
				if ps[i].policyTag == nil {
					ps[i].policyTag = p.s.programmePolicy(p.workerCtx, ps[i])
				}
			}
			p.mu.Lock()
			p.window = ps
			p.mu.Unlock()
			p.s.triggerBreakWarm(c.ID, ps, now)
		}
	}
}
func (p *scheduleBroadcastPlanner) plans(now time.Time) (broadcastPlan, *broadcastPlan) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastRequest.IsZero() || now.Sub(p.lastRequest) >= time.Second {
		select {
		case p.requests <- now:
			p.lastRequest = now
		default:
		}
	}
	for id, tail := range p.shortAirings {
		if !now.Before(tail.end) {
			delete(p.shortAirings, id)
		}
	}
	current := broadcastPlan{id: "screen-" + p.channel.ID}
	var next *broadcastPlan
	for _, programme := range p.window {
		if current.id != "screen-"+p.channel.ID && programme.Start.Before(current.end) {
			continue
		}
		plan := p.programme(programme, now)
		if !now.Before(programme.Start) && now.Before(programme.End) {
			current = plan
			if tail, ok := p.tailPlan(plan.id); ok {
				if soon := now.Add(programmePrewarm); !soon.Before(tail.start) {
					// The file ends before its slot does: the next one follows it.
					p.tellEndLocked(plan, tail.start, now)
				}
				if now.Before(tail.start) {
					return current, &tail
				}
				current = tail
			}
		} else if programme.Start.After(now) {
			next = &plan
			break
		}
	}
	return current, next
}

// A short ident must not hide the programme after it from prewarming.
func (p *scheduleBroadcastPlanner) prewarmPlans(now time.Time) []broadcastPlan {
	p.mu.Lock()
	defer p.mu.Unlock()
	var plans []broadcastPlan
	inPod := false
	for _, programme := range p.window {
		if !now.Before(programme.Start) && now.Before(programme.End) {
			inPod = programme.Item.Key == 0 && programme.Item.Slate != offAirSlate
			if len(p.shortAirings) > 0 {
				if tail, ok := p.shortAirings[broadcastProgrammeID(programme)]; ok && !now.Before(tail.start) {
					inPod = true
				}
			}
			break
		}
	}
	programmePrepared := false
	for _, programme := range p.window {
		if !programme.Start.After(now) {
			continue
		}
		lead := broadcastPrewarm
		if programme.Item.Key != 0 {
			lead = programmePrewarm
		}
		imminent := !programme.Start.After(now.Add(lead))
		// A pod's first programme is prepared from the beginning of the pod,
		// even when short intervening elements hide it beyond the usual lead.
		if (imminent && len(plans) < 7) || (inPod && !programmePrepared && programme.Item.Key != 0) {
			plans = append(plans, p.programme(programme))
		}
		if programme.Item.Key != 0 {
			programmePrepared = true
		}
	}
	return plans
}

func (p *scheduleBroadcastPlanner) programme(programme Programme, plannedAt ...time.Time) broadcastPlan {
	element := programme.Item.Slate
	if programme.Item.ReelClipID != "" {
		element = "reel"
	} else if programme.Item.Key != 0 {
		element = "programme"
	}
	isInterstitial := interstitial(programme.Item)
	liveMoment := false
	if isInterstitial && programme.Item.ReelClipID == "" && p.s != nil {
		_, liveMoment = p.s.o.Graphics.(liveMomentSource)
	}
	plan := broadcastPlan{blockID: programme.BlockID, mediaKey: programme.Item.Key, sourceOffset: programme.sourceOffset, interstitial: isInterstitial, liveMoment: liveMoment, fallback: programme.graphicsFallback, element: element, policy: programme.policyTag, programme: programme.Item.Key != 0, id: broadcastProgrammeID(programme), start: programme.Start, end: programme.End, airing: programme}
	if plan.programme {
		plan.failed = func(err error) time.Time {
			retry := p.s.o.Now().Add(15 * time.Second)
			if errors.Is(err, context.Canceled) {
				return retry
			}
			p.sourceMu.Lock()
			if state := p.sources[plan.id]; state != nil {
				if !state.playingSince.IsZero() && p.s.o.Now().Sub(state.playingSince) >= programmePlayedWell {
					state.startCounting()
				}
				state.playingSince = time.Time{}
				if state.release != "" {
					state.excluded[state.key] = append(state.excluded[state.key], state.release)
					state.release = ""
					retry = p.s.o.Now().Add(100 * time.Millisecond)
					if state.opens > 3 {
						retry = p.s.o.Now().Add(time.Second)
					}
				} else if !errors.Is(err, core.ErrStreamLimit) {
					if state.recoveryTried == nil && !state.brokeOff(p.s.o.Now()) && !(state.withoutCopy(programme.Item.Key) && p.movesUpLocked(programme)) {
						state.recoveryTried = make(map[core.RatingKey]bool)
					}
					retry = p.s.o.Now().Add(time.Second)
				}
				if retry.Before(state.notBefore) {
					retry = state.notBefore
				}
			}
			p.sourceMu.Unlock()
			return retry
		}
	}
	if isInterstitial {
		plan.failed = func(err error) time.Time {
			p.s.recordGraphicsSkip(p.channel, programme, err)
			// Refresh the input decision without changing any schedule boundary.
			select {
			case p.requests <- p.s.o.Now():
			default:
			}
			return programme.End
		}
	}
	plan.open = func(ctx context.Context) (transcode.Decoder, func(), error) {
		c := p.s.graphicsChannel(p.s.personalChannel(ctx, p.channel, &p.user))
		if p.s.o.Playback == nil && programme.Item.Slate == "" {
			return nil, nil, core.ErrNotAvailable
		}
		if programme.Item.ReelClipID != "" {
			reelID := programme.Item.ReelID
			if reelID == "" && programme.graphicsRequest != nil {
				reelID = programme.graphicsRequest.ReelID
			}
			path := p.s.openReelClipPath(c, reelID, programme.Item.ReelClipID)
			if path == "" {
				return nil, nil, core.ErrNotAvailable
			}
			decoder, err := p.runner.StartDecoder(ctx, transcode.DecoderRequest{SessionID: "reel-" + programme.Item.ReelClipID, InputURL: path, Format: p.format})
			return decoder, nil, err
		}
		if programme.Item.Slate != "" {
			if programme.Item.Slate == offAirSlate && (c.Look == nil || !c.Look.OffAir) {
				back := ""
				for _, next := range Schedule(p.s.graphicsChannel(c), programme.End, programme.End.Add(24*time.Hour)) {
					if next.Item.Key != 0 {
						back = next.Start.In(zoneOf(c.Timezone)).Format("3:04 PM")
						break
					}
				}
				return p.s.openSignalDecoder(ctx, p.s.screenRequestWithBack(c, offAirSlate, back), p.format)
			}
			var request core.ClipRequest
			if programme.graphicsRequest != nil {
				request = *programme.graphicsRequest
			} else {
				request = p.s.clipRequest(c, programme)
			}
			loop := programme.Item.Slate == offAirSlate || programme.Item.Slate == "standby"
			if !loop && programme.Item.Slate == "break" {
				if dur, ok := c.momentDuration("break"); ok && dur > 0 && programme.End.Sub(programme.Start) > dur {
					loop = true
				}
			}
			decoder, release, err := p.s.openGraphicsDecoder(ctx, p.runner, request, p.format, loop)
			if err != nil && programme.Item.Slate == offAirSlate {
				return p.s.openSignalDecoder(ctx, p.s.screenRequest(c, offAirSlate), p.format)
			}
			return decoder, release, err
		}

		return p.openProgrammeSources(ctx, c, programme, plan, plannedAt)
	}
	return plan
}

// movesUpLocked reports that the next programme starts early when there is no copy
// of this one. One that played and stopped is opened again instead. Where fixed times follow, or the owner chose substitutes, one of
// those takes its place instead.
func (p *scheduleBroadcastPlanner) movesUpLocked(programme Programme) bool {
	return !programme.standIn && p.maySkip(programme, false) && givesWay(p.channel)
}

// givesWay reports a channel whose next programme can start early.
func givesWay(c Channel) bool {
	_, _, endless := endlessLoop(c)
	return (endless || c.Personal != nil) && len(c.Fallback) == 0
}

func (p *scheduleBroadcastPlanner) broadcastLogger() *slog.Logger {
	return p.s.o.Logger.With("channel", p.channel.ID)
}

// Runtime preparation and retry identity includes the media and full interval.
// Guide IDs remain unchanged; an edited item can never inherit another input's
// prepared decoder, failure deadline, or latched fallback decision. A title is
// the same one when only its end moves, as its real length does.
func broadcastProgrammeID(p Programme) string {
	end := p.End.UnixNano()
	if p.Item.Key != 0 {
		end = 0
	}
	identity := fmt.Sprintf("%s/%s/%d/%s/%s/%s/%d/%d/%d", p.SourceID, p.Item.SourceID, p.Item.Key, p.Item.Slate, p.Item.ReelID, p.Item.ReelClipID, p.sourceOffset, p.Start.UnixNano(), end)
	hash := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("%x-%s", hash[:8], p.ID)
}

// The first picture is part of source admission, then transferred exactly once
// to the channel clock without restarting the decoder or losing opening audio.
type primedProgrammeDecoder struct {
	transcode.Decoder
	first *transcode.RawFrame
}

func (d *primedProgrammeDecoder) Next(ctx context.Context) (transcode.RawFrame, error) {
	if d.first != nil {
		f := *d.first
		d.first = nil
		return f, nil
	}
	return d.Decoder.Next(ctx)
}

func (d *primedProgrammeDecoder) Diagnostics() string {
	if source, ok := d.Decoder.(interface{ Diagnostics() string }); ok {
		return source.Diagnostics()
	}
	return ""
}
