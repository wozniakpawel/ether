package livetv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/markers"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const programmeSourceDeadline = 12 * time.Second
const programmeSourcePreference = 4 * time.Second

// programmeCopiesAgain is the least time between two more tries of a programme's
// copies once every copy has failed.
const programmeCopiesAgain = 30 * time.Second

// largerCopyTries is how often one opening may raise the limit: to the smallest
// listed copy, and once more when that file is larger than its listing.
const largerCopyTries = 2

// ownCopyTries is how many copies of the scheduled title one opening tries, one
// after the other, before a substitute may take its place.
const ownCopyTries = 3

// uhdCopyAgain is the least time between two reopenings of a 4K copy that failed.
const uhdCopyAgain = 5 * time.Minute

// errProgrammeOver is that the scheduled title itself has ended before its slot.
var errProgrammeOver = errors.New("programme is over")

type programmeSourceResult struct {
	decoder    transcode.Decoder
	release    func()
	candidate  Programme
	releaseID  string
	info       core.MediaInfo
	sourceWall time.Time
	offset     time.Duration
	measured   func() (time.Duration, bool) // see programmeTiming
	reducedUHD bool                         // a 4K copy on a smaller channel
	err        error
}

func (r *programmeSourceResult) close() {
	if r.decoder != nil {
		r.decoder.Close()
	}
	if r.release != nil {
		r.release()
	}
}

// sourceStateLocked is an airing's source history, created on first use.
func (p *scheduleBroadcastPlanner) sourceStateLocked(id string) *programmeSourceState {
	if p.sources == nil {
		p.sources = map[string]*programmeSourceState{}
	}
	state := p.sources[id]
	if state == nil {
		if len(p.sources) >= 16 {
			clear(p.sources)
		}
		state = &programmeSourceState{excluded: map[core.RatingKey][]string{}}
		p.sources[id] = state
	}
	return state
}

func (p *scheduleBroadcastPlanner) programmeCaps() core.ClientCaps {
	caps := p.caps
	caps.BroadcastBitrateKbps = 3000
	if p.format.Height >= 1080 {
		caps.BroadcastBitrateKbps = 6000
	}
	if p.format.Height <= 480 {
		caps.BroadcastBitrateKbps = 1500
	}
	if p.sourceKbps > 0 {
		caps.BroadcastBitrateKbps = p.sourceKbps
	}
	caps.MaxHeight, caps.MaxBitrateKbps = p.format.Height, caps.BroadcastBitrateKbps
	return caps
}

// Acquisition starts when the frame clock first opens the airing, alongside
// its title. Only verified substitutes may race the scheduled programme.
// After an on-air failure, discovery can prepare one new substitute per
// attempt while the channel keeps publishing.
func (p *scheduleBroadcastPlanner) openProgrammeSources(parent context.Context, c Channel, programme Programme, plan broadcastPlan, plannedAt []time.Time) (decoder transcode.Decoder, release func(), err error) {
	p.sourceMu.Lock()
	admitted := p.sourceStateLocked(plan.id).admit(programme.Start, p.s.o.Now())
	p.sourceMu.Unlock()
	if !admitted {
		return nil, nil, core.ErrNotAvailable
	}
	defer func() {
		if errors.Is(err, core.ErrStreamLimit) || errors.Is(err, context.Canceled) {
			p.sourceMu.Lock()
			p.sourceStateLocked(plan.id).opens-- // nobody's server was asked in vain
			p.sourceMu.Unlock()
		}
	}()
	if winner := p.openBestCopy(parent, c, programme, plan, plannedAt); winner != nil {
		return p.airProgrammeSource(parent, c, programme, plan, winner)
	}
	outputNow := func() time.Time {
		if now := p.s.o.Now(); len(plannedAt) == 0 || now.After(plannedAt[0]) {
			return now
		}
		return plannedAt[0] // the output's clock runs ahead
	}
	ctx, cancel := context.WithTimeout(parent, programmeSourceDeadline)
	defer cancel()
	p.sourceMu.Lock()
	state := p.sourceStateLocked(plan.id)
	state.release = ""
	recoveryTried := state.recoveryTried
	missing := func(key core.RatingKey) bool { return p.s.o.Now().Before(state.missing[key].until) }
	p.sourceMu.Unlock()
	var candidates []Programme
	if recoveryTried != nil {
		candidates = p.s.virtualCandidates(c, programme)
		// Visit alternatives once per sweep. When exhausted, give the scheduled
		// item another chance rather than permanently blacklisting the airing.
		candidates = slices.DeleteFunc(candidates, func(candidate Programme) bool {
			key := candidate.Item.Key
			return key == programme.Item.Key || recoveryTried[key] ||
				p.s.knownUnavailable(ctx, key) || !p.s.allowed(ctx, &p.user, c, &candidate)
		})
		if len(candidates) == 0 {
			p.sourceMu.Lock()
			state.recoveryTried = nil
			// The copies that failed are opened again too, the smallest first: the
			// source may only have been slow for a while.
			if now := p.s.o.Now(); !now.Before(state.tryAgainAfter) {
				state.reopenedAt = time.Time{}
				state.tryAgainAfter = now.Add(programmeCopiesAgain)
				if len(state.excluded[programme.Item.Key]) > 0 {
					state.smallFirst = true
					delete(state.excluded, programme.Item.Key)
					delete(state.missing, programme.Item.Key)
				}
			}
			p.sourceMu.Unlock()
			recoveryTried = nil
		}
	}
	results := make(chan programmeSourceResult, 3)
	active, attempts := 0, 0
	tried := map[core.RatingKey]bool{}
	caps := p.programmeCaps()
	ready, hasReady := p.s.o.Playback.(interface {
		ChannelReadyRelease(context.Context, *core.User, core.RatingKey, core.ClientCaps) (string, bool)
	})
	recovering := recoveryTried != nil
	p.sourceMu.Lock()
	first := caps
	if !recovering && !state.smallFirst && len(state.excluded[programme.Item.Key]) == 0 {
		first.BroadcastBitrateKbps = max(caps.BroadcastBitrateKbps, p.firstKbps)
		first.MaxBitrateKbps = first.BroadcastBitrateKbps
	}
	skip := missing(programme.Item.Key)
	// gone is that there is no copy of the title: no substitute takes its place.
	movesUp := !recovering && !state.played && !outputNow().Before(programme.Start) && p.movesUpLocked(programme)
	gone := skip && movesUp
	// ends is that a file of unknown length can end at this place. Before it, or
	// while nothing says so, one that ran out only broke off: it goes on when it can,
	// and no other title takes its place.
	broken := state.brokeOff(p.s.o.Now())
	ends := endsHere(programme.Item, programme.Offset(outputNow()))
	candidates = slices.DeleteFunc(candidates, func(candidate Programme) bool { return missing(candidate.Item.Key) })
	p.sourceMu.Unlock()
	start := func(candidate Programme, ready string) {
		tried[candidate.Item.Key] = true
		if recoveryTried != nil {
			recoveryTried[candidate.Item.Key] = true
		}
		p.sourceMu.Lock()
		cc := caps
		if candidate.Item.Key == programme.Item.Key {
			cc = first
		}
		cc.BroadcastExclude = append([]string(nil), state.excluded[candidate.Item.Key]...)
		p.sourceMu.Unlock()
		cc.BroadcastReadyRelease = ready
		active++
		attempts++
		go func() {
			results <- p.openProgrammeCandidate(ctx, parent, c, programme, candidate, plan, plannedAt, cc, recovering)
		}()
	}
	pinned := programme.Item.BreakReleaseID != "" && len(programme.Item.BreakPointsMS) > 0
	if !recovering && !skip && !p.s.knownUnavailable(ctx, programme.Item.Key) && p.s.allowed(ctx, &p.user, c, &programme) {
		id := ""
		if hasReady && !pinned {
			p.sourceMu.Lock()
			sc := first
			sc.BroadcastExclude = append([]string(nil), state.excluded[programme.Item.Key]...)
			p.sourceMu.Unlock()
			id, _ = ready.ChannelReadyRelease(ctx, &p.user, programme.Item.Key, sc)
		}
		start(programme, id)
	}
	if !recovering {
		candidates = p.s.virtualCandidates(c, programme)
	}

	// Readiness is queried only from bounded local evidence. A concurrently
	// finishing active-viewer validation may make a substitute eligible here.
	launchReady := func() bool {
		if broken || (pinned && !recovering) || !hasReady {
			return false
		}
		pending := false
		for _, candidate := range candidates {
			if attempts >= 3 {
				return false
			}
			if tried[candidate.Item.Key] || candidate.Item.Key == programme.Item.Key || !p.s.allowed(ctx, &p.user, c, &candidate) {
				continue
			}
			if _, ok := joinStandIn(programme, candidate.Item, p.s.o.Now()); !ok && !recovering {
				continue
			}
			p.sourceMu.Lock()
			cc := caps
			cc.BroadcastExclude = append([]string(nil), state.excluded[candidate.Item.Key]...)
			p.sourceMu.Unlock()
			if id, ok := ready.ChannelReadyRelease(ctx, &p.user, candidate.Item.Key, cc); ok {
				start(candidate, id)
			} else {
				pending = true
			}
		}
		return pending && attempts < 3
	}
	pending := launchReady()
	if recovering && attempts < 3 {
		for _, candidate := range candidates {
			if !tried[candidate.Item.Key] {
				start(candidate, "")
				break
			}
		}
	}
	// smallest opens the smallest copy there is, when all are above the limit.
	larger := 0
	smallest := func(err error) bool {
		var limit *core.ChannelSourceLimitError
		if larger == largerCopyTries || pinned || recovering || !errors.As(err, &limit) || first.BroadcastLastResort && limit.NeedsKbps <= first.BroadcastBitrateKbps {
			return false
		}
		larger++
		first.BroadcastLastResort = true
		first.BroadcastBitrateKbps, first.MaxBitrateKbps = limit.NeedsKbps, limit.NeedsKbps
		start(programme, "")
		attempts-- // it takes no substitute's place
		return true
	}
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	uhd, uhdAgain := p.openReadyUHD(ctx, parent, c, programme, plan, plannedAt, pinned || recovering)
	uhdWon := false
	prefer := time.NewTimer(programmeSourcePreference)
	defer prefer.Stop()
	preferDone := false
	var winner, backup, again *programmeSourceResult
	last := error(core.ErrNotAvailable)
	// over is that the title has ended: a second copy says so too, or there is no
	// other. The first one alone may be cut off.
	over := false
	alone := false // the title's own copy failed, and another title won't replace it
	copies := 1
	// nextCopy opens another copy of the title, and holds a substitute back that long.
	nextCopy := func() {
		copies++
		preferDone = false
		prefer.Stop()
		start(programme, "")
		attempts-- // it takes no substitute's place
	}
	p.sourceMu.Lock()
	asking := len(state.ended) > 0
	reopened := false // the copies that failed, once more
	if tried[programme.Item.Key] && len(state.excluded[programme.Item.Key]) > 0 {
		prefer.Stop() // this is the next copy already
	}
	p.sourceMu.Unlock()
	for winner == nil && (!gone || uhd != nil) {
		if (over || broken || alone && active == 0) && backup != nil && backup.candidate.Item.Key != programme.Item.Key {
			go backup.close() // its own card follows a title that is over
			backup = nil
		}
		if active == 0 && uhd == nil && backup != nil {
			winner = backup
			backup = nil
			break
		}
		if active == 0 && (!pending || over) && uhd == nil {
			break
		}
		select {
		case r := <-results:
			active--
			if r.err != nil {
				last = r.err
				alone = alone || movesUp && r.candidate.Item.Key == programme.Item.Key
				pending = pending && !alone
				p.sourceMu.Lock()
				ended := errors.Is(r.err, errProgrammeOver) || ends && !state.ranOut.IsZero() && r.candidate.Item.Key == programme.Item.Key && r.releaseID != "" && errors.Is(r.err, io.EOF)
				p.sourceMu.Unlock()
				if ended {
					p.sourceMu.Lock()
					over = state.noteEnded(r.releaseID) || pinned || r.releaseID == ""
					if !over {
						state.excluded[r.candidate.Item.Key] = append(state.excluded[r.candidate.Item.Key], r.releaseID)
					}
					p.sourceMu.Unlock()
					if !over {
						nextCopy()
						asking = true
					}
				} else if r.releaseID != "" && ctx.Err() == nil && !errors.Is(r.err, context.Canceled) {
					p.sourceMu.Lock()
					state.excluded[r.candidate.Item.Key] = append(state.excluded[r.candidate.Item.Key], r.releaseID)
					another := r.candidate.Item.Key == programme.Item.Key && !pinned && !recovering && copies < ownCopyTries
					if another {
						state.opens++
					}
					p.sourceMu.Unlock()
					if another {
						if !first.BroadcastLastResort {
							first = caps
						}
						nextCopy()
					}
				} else if key := r.candidate.Item.Key; ctx.Err() == nil && errors.Is(r.err, core.ErrNotAvailable) && (key != programme.Item.Key || !smallest(r.err)) {
					p.sourceMu.Lock()
					if key == programme.Item.Key && !state.ranOut.IsZero() && !reopened && !asking && len(state.excluded[key]) > 0 {
						// The only copy ran out and nobody knows its length. It is over if
						// there is nothing more at this place.
						delete(state.excluded, key)
						p.sourceMu.Unlock()
						reopened = true
						nextCopy()
						continue
					}
					state.noCopy(key, p.s.o.Now())
					if key == programme.Item.Key {
						over = over || asking
						gone = movesUp
					}
					p.sourceMu.Unlock()
				}
			} else if r.candidate.Item.Key == programme.Item.Key || preferDone && !over {
				winner = &r
			} else if backup == nil {
				backup = &r
			} else {
				r.close()
			}
		case r := <-uhd:
			uhd = nil
			if r.err == nil && uhdAgain && !preferDone && (active > 0 || pending) {
				// It stalled on air: an ordinary copy comes first now.
				if backup != nil {
					go backup.close()
				}
				backup, again = &r, &r
			} else if r.err == nil {
				winner, uhdWon = &r, true
			} else if r.releaseID != "" && ctx.Err() == nil {
				p.sourceMu.Lock()
				state.excluded[programme.Item.Key] = append(state.excluded[programme.Item.Key], r.releaseID)
				p.sourceMu.Unlock()
			}
		case <-prefer.C:
			preferDone = true
			if backup != nil {
				winner = backup
				backup = nil
			}
		case <-poll.C:
			pending = !asking && !over && !alone && launchReady()
		case <-ctx.Done():
			last = ctx.Err()
			if backup != nil {
				winner = backup
				backup = nil
			}
			goto settled
		}
	}
settled:
	cancel()
	uhdWon = uhdWon || winner != nil && winner == again
	select {
	case r := <-uhd: // both are open: take the 4K copy
		uhd = nil
		if r.err == nil && !uhdAgain && winner != nil && winner.candidate.Item.Key == programme.Item.Key {
			ordinary := winner
			winner, uhdWon = &r, true
			go ordinary.close()
		} else {
			r.close()
		}
	default:
	}
	// Every loser is joined and closed; none can publish a late session after
	// the winner is handed to the continuous channel clock.
	join := func() {
		for active > 0 {
			r := <-results
			active--
			r.close()
		}
	}
	if uhdWon {
		go join() // the 4K copy has its own session and waits for no other
	} else {
		join()
	}
	if backup != nil {
		if uhdWon || backup == again { // the 4K copy has its own session
			go backup.close()
		} else {
			backup.close()
		}
	}
	if uhd != nil {
		go func() { // it has its own session; closing it must not hold up the tune
			r := <-uhd
			r.close()
		}()
	}
	if winner == nil && gone && parent.Err() == nil {
		p.titleFailed(programme)
	}
	if winner == nil && gone && parent.Err() == nil && p.maySkip(programme, false) {
		if winner = p.openReducedUHD(parent, c, programme, plan, plannedAt); winner == nil {
			over = true
			p.maySkip(programme, true)
		}
	}
	if winner == nil && over && parent.Err() == nil {
		p.endProgramme(plan, outputNow()) // the next programme's card, as for those who watched the end
		return nil, nil, last
	}
	if winner == nil && !pinned {
		winner = p.openReducedUHD(parent, c, programme, plan, plannedAt)
	}
	if winner == nil {
		return nil, nil, last
	}
	return p.airProgrammeSource(parent, c, programme, plan, winner)
}

const (
	// A programme's best copy may use the time before it airs, but must leave
	// enough to open the ordinary copy as always.
	bestCopyReserve = 30 * time.Second
	bestCopyLeast   = 15 * time.Second
	bestCopyMost    = time.Minute
)

// preloadCaps asks for a title's best copy for this channel's picture.
func (p *scheduleBroadcastPlanner) preloadCaps() core.ClientCaps {
	caps := p.programmeCaps()
	caps.BroadcastPreloadSource = true
	if p.format.Height > 1080 {
		caps.BroadcastSourceMaxHeight = 2160
	}
	return caps
}

// openReducedUHD opens the title's 4K copy for a smaller channel, when no other
// copy could be opened: a channel that found no room for a 4K picture still
// shows a film that exists only in 4K. Only a server that can play 4K channels
// does this. nil means that there is no such copy, or that it already failed.
func (p *scheduleBroadcastPlanner) openReducedUHD(parent context.Context, c Channel, programme Programme, plan broadcastPlan, plannedAt []time.Time) *programmeSourceResult {
	if p.format.Height > 1080 || programme.Item.Key == 0 || parent.Err() != nil || !p.s.convertsUHD() {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, programmeSourceDeadline)
	defer cancel()
	caps := p.preloadCaps()
	caps.BroadcastSourceMaxHeight = 2160
	id, ok := p.readyUHDCopy(ctx, c, programme, caps)
	if !ok {
		return nil
	}
	p.sourceMu.Lock()
	state := p.sourceStateLocked(plan.id)
	now := p.s.o.Now()
	if now.Sub(state.reducedSince) >= uhdCopyAgain {
		state.reducedSince, state.reducedOpens = now, 0
	}
	state.reducedOpens++
	tooOften := state.reducedOpens > 2 // once more after a mishap, then not for a while
	p.sourceMu.Unlock()
	if tooOften {
		return nil
	}
	caps.BroadcastReadyRelease = id
	result := p.openProgrammeCandidate(ctx, parent, c, programme, programme, plan, plannedAt, caps, false)
	if result.err != nil {
		p.broadcastLogger().Info("4K copy not used for a smaller channel", "programme", programme.ID, "reason", result.err)
		return nil
	}
	result.reducedUHD = true
	p.broadcastLogger().Info("smaller channel shows the 4K copy, the only one there is", "programme", programme.ID, "release", id, "height", p.format.Height)
	return &result
}

// readyUHDCopy is the title's 4K copy that is known to be ready. It never searches.
func (p *scheduleBroadcastPlanner) readyUHDCopy(ctx context.Context, c Channel, programme Programme, caps core.ClientCaps) (string, bool) {
	ready, ok := p.s.o.Playback.(interface {
		ChannelReadyRelease(context.Context, *core.User, core.RatingKey, core.ClientCaps) (string, bool)
	})
	if !ok || !p.s.allowed(ctx, &p.user, c, &programme) {
		return "", false
	}
	return ready.ChannelReadyRelease(ctx, &p.user, programme.Item.Key, caps)
}

// openBestCopy opens an upcoming programme's best copy, chosen as for a movie
// and without the ordinary channel limit on its size. nil means that there is
// no time for it, or that it did not open: the ordinary copy is used.
func (p *scheduleBroadcastPlanner) openBestCopy(parent context.Context, c Channel, programme Programme, plan broadcastPlan, plannedAt []time.Time) *programmeSourceResult {
	spare := min(bestCopyMost, programme.Start.Sub(p.s.o.Now())-bestCopyReserve)
	if spare < bestCopyLeast || programme.Item.Key == 0 || programme.Item.BreakReleaseID != "" ||
		p.s.knownUnavailable(parent, programme.Item.Key) || !p.s.allowed(parent, &p.user, c, &programme) {
		return nil
	}
	p.sourceMu.Lock()
	if state := p.sources[plan.id]; state != nil && (state.recoveryTried != nil || len(state.excluded[programme.Item.Key]) > 0) {
		p.sourceMu.Unlock()
		return nil // it already failed once for this airing
	}
	p.sourceMu.Unlock()
	ctx, cancel := context.WithTimeout(parent, spare)
	defer cancel()
	caps := p.preloadCaps()
	result := p.openProgrammeCandidate(ctx, parent, c, programme, programme, plan, plannedAt, caps, false)
	if result.err != nil {
		p.s.o.Logger.Info("library channel uses the ordinary copy", "channel", c.ID, "programme", programme.ID, "reason", result.err)
		return nil
	}
	attrs := []any{"channel", c.ID, "programme", programme.ID, "release", result.releaseID, "bitrate_kbps", result.info.BitrateKbps}
	if v := result.info.Video(); v != nil {
		attrs = append(attrs, "height", v.Height, "codec", v.Codec)
	}
	p.s.o.Logger.Info("library channel prepared the best copy", attrs...)
	return &result
}

// openReadyUHD opens the title's 4K copy for a 4K channel that starts in the
// middle of it, if one is already known to be ready. It never searches. The
// result is nil when there is nothing to wait for. A copy that failed is
// opened once more at once, reported by again: it may be the only one there is.
func (p *scheduleBroadcastPlanner) openReadyUHD(ctx, parent context.Context, c Channel, programme Programme, plan broadcastPlan, plannedAt []time.Time, skip bool) (result <-chan programmeSourceResult, again bool) {
	if skip || p.format.Height <= 1080 {
		return nil, false
	}
	p.sourceMu.Lock()
	state := p.sourceStateLocked(plan.id)
	again = len(state.excluded[programme.Item.Key]) > 0
	now := p.s.o.Now()
	skip = again && !state.reopenedAt.IsZero() && now.Sub(state.reopenedAt) < uhdCopyAgain
	if again && !skip {
		state.reopenedAt = now
	}
	p.sourceMu.Unlock()
	if skip {
		return nil, false
	}
	out := make(chan programmeSourceResult, 1)
	go func() {
		caps := p.preloadCaps()
		id, ok := p.readyUHDCopy(ctx, c, programme, caps)
		if !ok {
			out <- programmeSourceResult{err: core.ErrNotAvailable}
			return
		}
		caps.BroadcastReadyRelease = id
		result := p.openProgrammeCandidate(ctx, parent, c, programme, programme, plan, plannedAt, caps, false)
		if result.err != nil {
			p.broadcastLogger().Info("ready 4K copy not used", "programme", programme.ID, "reason", result.err)
		}
		out <- result
	}()
	return out, again
}

// airProgrammeSource hands an opened source to the channel.
func (p *scheduleBroadcastPlanner) airProgrammeSource(parent context.Context, c Channel, programme Programme, plan broadcastPlan, winner *programmeSourceResult) (transcode.Decoder, func(), error) {
	p.sourceMu.Lock()
	state := p.sourceStateLocked(plan.id)
	state.key, state.release = winner.candidate.Item.Key, winner.releaseID
	state.ranOut = time.Time{}
	state.playingSince, state.ended, state.played = p.s.o.Now(), nil, true
	if state.playingSince.Before(programme.Start) {
		state.playingSince = programme.Start
	}
	p.sourceMu.Unlock()
	if winner.candidate.Item.Key != programme.Item.Key {
		p.s.latchProgramme(winner.candidate)
	} else if !winner.info.Estimated && !winner.info.DurationEstimated {
		p.s.programmeOpened(p.s.forViewer(p.channel, &p.user), programme, winner.info.Duration, winner.releaseID)
	}
	duration := winner.info.Duration
	if winner.info.Estimated {
		// The fallback duration comes from the same catalogue as the slot.
		duration = 0
	}
	d := &overlayDecoder{source: programmeTiming{
		duration: duration, estimated: winner.info.DurationEstimated, offset: winner.offset,
		sourceOffset: winner.candidate.sourceOffset, measured: winner.measured,
	}, policy: p.s.programmePolicy(parent, winner.candidate), Decoder: winner.decoder, wallStart: winner.sourceWall, format: p.format, reducedUHD: winner.reducedUHD, overlays: p.prepareProgrammeOverlays(parent, programme, winner.info.Chapters)}
	release := winner.release
	if winner.candidate.Item.Key == programme.Item.Key {
		var ends time.Time
		if duration > 0 && !winner.info.DurationEstimated {
			ends = programme.Start.Add(duration - winner.candidate.sourceOffset)
		}
		closed := p.fileOpened(programme, ends)
		release = func() { closed(); winner.release() }
	}
	return d, release, nil
}

// startProgrammeDecoder opens a source up to its first picture. A 4K channel
// decodes and converts on the graphics card; if that does not work for this
// file it uses the processor, and then, for an SDR file, the ordinary decoder.
// A 4K copy on a smaller channel uses the processor only when the graphics card
// already decodes 4K for someone else.
func (p *scheduleBroadcastPlanner) startProgrammeDecoder(ctx, life context.Context, request transcode.DecoderRequest) (transcode.Decoder, transcode.RawFrame, error) {
	open := func(request transcode.DecoderRequest) (transcode.Decoder, transcode.RawFrame, error) {
		decoder, err := p.runner.StartDecoder(life, request)
		if err != nil {
			return nil, transcode.RawFrame{}, err
		}
		first, err := decoder.Next(ctx)
		if err == nil && !validRawFrame(p.format, first) {
			err = fmt.Errorf("programme decoder returned an invalid first picture")
		}
		if err != nil {
			decoder.Close()
			return nil, transcode.RawFrame{}, err
		}
		return decoder, first, nil
	}
	if p.format.Height <= 1080 || request.InputVideo == nil {
		decoder, first, err := open(request)
		if request.Convert && errors.Is(err, transcode.ErrTooManyTranscodes) && ctx.Err() == nil {
			// Someone else is decoding 4K on the graphics card. If the
			// processor can't keep up either, the copy gives way soon.
			request.SoftwareDecode = true
			return open(request)
		}
		return decoder, first, err
	}
	request.Convert = true
	decoder, first, err := open(request)
	if err == nil || ctx.Err() != nil {
		return decoder, first, err
	}
	p.broadcastLogger().Warn("4K channel source could not use the graphics card", "reason", err)
	request.SoftwareDecode = true
	if decoder, first, err = open(request); err == nil || ctx.Err() != nil || request.InputVideo.ColorTransfer == "smpte2084" || request.InputVideo.ColorTransfer == "arib-std-b67" {
		return decoder, first, err
	}
	request.Convert = false
	return open(request)
}

func (p *scheduleBroadcastPlanner) openProgrammeCandidate(ctx, parent context.Context, c Channel, programme, candidate Programme, plan broadcastPlan, plannedAt []time.Time, caps core.ClientCaps, recovering bool) (result programmeSourceResult) {
	result.candidate = candidate
	group := "broadcast-" + c.ID
	if c.Personal != nil {
		group += "-viewer-" + strconv.FormatInt(p.user.ID, 10)
	}
	caps.ClientID = core.ChannelInputClientID(plan.id, candidate.Item.Key)
	if caps.OpensReadyUHDChannelSource() {
		caps.ClientID += "/uhd" // opened beside the ordinary copy
	}
	var ps *core.PlaySession
	var err error
	if candidate.Item.BreakReleaseID != "" && len(candidate.Item.BreakPointsMS) > 0 {
		pinned, ok := p.s.o.Playback.(interface {
			PrepareChannelRelease(context.Context, *core.User, core.RatingKey, core.ClientCaps, string, string) (*core.PlaySession, error)
		})
		if !ok {
			result.err = core.ErrSourceChanged
			return
		}
		ps, err = pinned.PrepareChannelRelease(ctx, &p.user, candidate.Item.Key, caps, group, candidate.Item.BreakReleaseID)
		if err == nil {
			pin, ok := p.s.o.Playback.(core.PlaybackRevisionPin)
			if !ok {
				err = core.ErrSourceChanged
			} else {
				err = pin.PinSourceRevision(ctx, ps.ID, candidate.Item.BreakRevision)
			}
			if err != nil {
				p.s.o.Playback.Stop(ps.ID)
			}
		}
	} else if grouped, ok := p.s.o.Playback.(core.ChannelPreparer); ok {
		ps, err = grouped.PrepareChannel(ctx, &p.user, candidate.Item.Key, caps, group)
	} else {
		ps, err = p.s.o.Playback.Prepare(ctx, &p.user, candidate.Item.Key, caps)
	}
	if err != nil {
		result.err = err
		return
	}
	result.releaseID = ps.SourceReleaseID()
	life, stopLife := context.WithCancel(parent)
	result.release = func() { stopLife(); p.s.o.Playback.Stop(ps.ID) }
	defer func() {
		if result.err != nil {
			result.close()
			result.decoder = nil
			result.release = nil
		}
	}()
	if ctx.Err() != nil {
		result.err = ctx.Err()
		return
	}
	now := p.s.o.Now()
	if len(plannedAt) > 0 && plannedAt[0].After(now) {
		now = plannedAt[0]
	}
	if p.joinAt.After(now) {
		now = p.joinAt
	}
	var offset time.Duration
	if candidate.Item.Key != programme.Item.Key {
		sub, ok := joinStandIn(programme, candidate.Item, now)
		if !ok {
			if !recovering {
				result.err = core.ErrNotAvailable
				return
			}
			// A short substitute can still air from its beginning. The
			// normal source-end handling fills any remaining slot time.
			sub = programme
			sub.Item = candidate.Item
			sub.policyTag = nil
			sub.sourceOffset = -max(0, now.Sub(programme.Start))
		}
		candidate = sub
		offset = sub.Offset(now)
	} else {
		at := now
		if at.Before(programme.Start) {
			at = programme.Start
		}
		offset = programme.Offset(at)
	}
	result.candidate = candidate
	result.offset = offset
	info := ps.Info
	// Source preparation can return its estimate while a probe finishes.
	// Use the latest facts before opening either an indexed or a regular input.
	result.measured = func() (time.Duration, bool) {
		latest, ok := p.s.o.Playback.Session(ps.ID)
		if !ok || latest.Info.Estimated || latest.Info.DurationEstimated || latest.Info.Duration <= 0 {
			return 0, false
		}
		return latest.Info.Duration, true
	}
	if info.Estimated || info.DurationEstimated || info.Duration <= 0 {
		if latest, ok := p.s.o.Playback.Session(ps.ID); ok && !latest.Info.Estimated {
			info = latest.Info
		}
	}
	if info.Duration > 0 && offset >= info.Duration {
		result.err = fmt.Errorf("programme offset %s reaches source duration %s", offset, info.Duration)
		// A guide says 30 minutes where an episode has 22. A file far shorter
		// than that is no measure for the programme.
		if candidate.Item.Key == programme.Item.Key && !info.Estimated && !info.DurationEstimated && info.Duration >= programme.End.Sub(programme.Start)/2 {
			result.err = fmt.Errorf("%w: %w", errProgrammeOver, result.err)
		}
		return
	}
	result.sourceWall = time.Now()
	if ahead := now.Sub(p.s.o.Now()); ahead > 0 {
		result.sourceWall = result.sourceWall.Add(ahead)
	}
	if programme.Start.After(now) {
		result.sourceWall = result.sourceWall.Add(programme.Start.Sub(now))
	}
	p.s.o.Logger.Debug("broadcast programme decoder start", "channel", c.ID, "programme", programme.ID, "playback", ps.ID, "offset", offset)
	input := p.s.o.Playback.InputURL(ps.ID)
	seeked := false
	trim := offset
	if index, ok := p.s.o.Playback.(interface {
		IndexedInput(context.Context, string, time.Duration) (string, time.Duration, bool)
	}); ok {
		if url, remaining, ready := index.IndexedInput(ctx, input, offset); ready {
			input = url
			trim = remaining
			seeked = true
		}
	}
	if ctx.Err() != nil {
		result.err = ctx.Err()
		return
	}
	audio := p.s.programmeAudioTrack(ctx, &p.user, info, candidate.Item.Key)
	var first transcode.RawFrame
	result.decoder, first, result.err = p.startProgrammeDecoder(ctx, life, transcode.DecoderRequest{SessionID: group + "-" + candidate.ID + "-" + strconv.FormatUint(uint64(candidate.Item.Key), 10), InputURL: input, Offset: trim, Seeked: seeked, Format: p.format, AudioIndex: audio, InputVideo: info.Video(), Convert: p.format.Height <= 1080 && caps.OpensReadyUHDChannelSource(), DecodeOwner: group})
	if result.err != nil {
		return
	}
	result.decoder = &primedProgrammeDecoder{Decoder: result.decoder, first: &first}
	if programme.naturalBreaks && p.s.o.BreakAnalyzer != nil && candidate.Item.Key.Kind() == core.KindEpisode {
		input := markers.PlaybackBreakInput(ps)
		input.Info = core.MediaInfo{Duration: info.Duration, Size: info.Size, Estimated: info.Estimated}
		if input.Revision != "" {
			result.decoder = &breakTapDecoder{Decoder: result.decoder, tap: markers.NewBreakTap(info.Duration), input: input, format: p.format, at: offset, output: p.s.breakObserved}
		}
	}
	result.info = info
	return
}
