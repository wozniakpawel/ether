package livetv

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

const programmeEOFMargin = 3 * time.Second

type programmeTiming struct {
	duration     time.Duration
	estimated    bool
	offset       time.Duration // source position of the decoder's first frame
	sourceOffset time.Duration // source position at the scheduled start
	// measured is the file's length once it is known, for one that opened before.
	measured func() (time.Duration, bool)
}

type programmeTail struct {
	id, blockID string
	start, end  time.Time
}

func (t programmeTail) programme() Programme {
	return Programme{
		ID: t.id, BlockID: t.blockID, Start: t.start, End: t.end,
		Item: Item{Slate: "break", DurationMS: t.end.Sub(t.start).Milliseconds()},
	}
}

// Trim the active airing against the selected file. Keep the guide and
// following boundaries stable and cover the remainder with a break bumper.
func (p *scheduleBroadcastPlanner) noteProgrammeDuration(plan broadcastPlan, source programmeTiming, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if source.duration <= 0 || source.estimated || !plausibleLength(plan.airing.Item, source.duration) {
		delete(p.shortAirings, plan.id)
		return
	}
	p.setProgrammeEnd(plan, maxTime(now, plan.start.Add(source.duration-source.sourceOffset)))
}

// Caller holds p.mu. The broadcast plan ID binds this tail to the media
// and interval it was calculated for.
func (p *scheduleBroadcastPlanner) setProgrammeEnd(plan broadcastPlan, end time.Time) {
	if !end.Before(plan.end) {
		delete(p.shortAirings, plan.id)
		return
	}
	if p.shortAirings == nil {
		p.shortAirings = make(map[string]programmeTail)
	}
	p.shortAirings[plan.id] = programmeTail{
		id: plan.id + "-source-end", blockID: plan.blockID, start: end, end: plan.end,
	}
}

// endProgramme ends the programme on air now. The card stands until the next one
// opens, which starts early for everybody.
func (p *scheduleBroadcastPlanner) endProgramme(plan broadcastPlan, now time.Time) {
	p.mu.Lock()
	p.setProgrammeEnd(plan, now)
	p.tellEndLocked(plan, now, now)
	p.mu.Unlock()
}

// tellEndLocked lets the next programme follow at the end of this one, once, and as
// soon as no other picture of the channel shows a longer copy.
func (p *scheduleBroadcastPlanner) tellEndLocked(plan broadcastPlan, end, now time.Time) {
	if !end.After(now) {
		end = now.Add(nextOpens)
	}
	if p.toldEnd != plan.id && !p.shownLonger(plan.airing, end) {
		p.toldEnd = plan.id
		p.s.programmeEnds(p.s.forViewer(p.channel, &p.user), plan.airing, end)
	}
}

func (p *scheduleBroadcastPlanner) tailPlan(id string) (broadcastPlan, bool) {
	tail, ok := p.shortAirings[id]
	if !ok {
		return broadcastPlan{}, false
	}
	fill := tail.programme()
	return broadcastPlan{
		id: tail.id, start: tail.start, end: tail.end,
		element: "break", interstitial: true, liveMoment: true,
		open: func(ctx context.Context) (transcode.Decoder, func(), error) {
			c := p.s.personalChannel(ctx, p.channel, &p.user)
			request := p.s.clipRequest(c, fill)
			if decoder, release, err := p.s.openGraphicsDecoder(ctx, p.runner, request, p.format, true); err == nil {
				return decoder, release, nil
			}
			request.Bind["screen.reason"] = "moment"
			return p.s.openSignalDecoder(ctx, request, p.format)
		},
	}, true
}

// endsHere reports whether a file that stops at this place can be over. With no
// length known it can as well have broken off.
func endsHere(item Item, place time.Duration) bool {
	return place >= time.Duration(item.DurationMS)*time.Millisecond || plausibleLength(item, place)
}

func (b *broadcast) finishedProgramme(plan broadcastPlan, input *broadcastInput, now time.Time) bool {
	p, ok := b.planner.(*scheduleBroadcastPlanner)
	if !ok || !plan.programme || plan.mediaKey == 0 || input.lastFrameAt.IsZero() {
		return false
	}
	source := input.source
	position := source.offset + b.format.FrameTime(input.decodedFrames)
	if (source.duration <= 0 || source.estimated) && source.measured != nil {
		length, ok := source.measured()
		if ok {
			source.duration = length
		}
		p.sourceMu.Lock()
		if state := p.sourceStateLocked(plan.id); ok {
			state.ranOut = time.Time{}
		} else {
			state.ranOut = p.s.o.Now()
		}
		p.sourceMu.Unlock()
	}
	atSourceEnd := source.duration > 0 && position >= source.duration-programmeEOFMargin
	if atSourceEnd && plan.end.After(now.Add(programmeEOFMargin)) && (source.estimated || input.source.duration <= 0 || !plausibleLength(plan.airing.Item, source.duration)) {
		// The file ended in full, but it can be cut off. Another copy is asked for;
		// without one, or when that says the same, the programme is over.
		p.sourceMu.Lock()
		state := p.sourceStateLocked(plan.id)
		atSourceEnd = state.noteEnded(state.release)
		p.sourceMu.Unlock()
	}
	if !atSourceEnd && plan.end.After(now.Add(programmeEOFMargin)) {
		return false
	}
	p.endProgramme(plan, now)
	b.logger.Debug("broadcast programme finished", "input", plan.id, "sourcePosition", position, "sourceDuration", source.duration, "slotEnd", plan.end)
	return true
}
