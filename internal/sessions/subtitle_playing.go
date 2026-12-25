package sessions

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

// PlayingSubtitleSession identifies an authenticated playback session. It carries
// no media capability, provider secret or mutable source handle.
type PlayingSubtitleSession struct {
	Access                       frontend.SessionAccess
	ID, SourceID, SourceRevision string
	Item                         core.RatingKey
	Options                      core.DecideOptions
	ManualSubtitle               bool
	OnStartTrack                 func(core.StreamInfo)
	OnStartSearch                func(began time.Time)
	// AwaitPublication, when set, must return nil before a startup track is
	// published. A worker begun at Open waits here for StartStream to finish.
	AwaitPublication func(context.Context) error
	// AwaitAnswer, when set, returns nil once the play answer waits for the
	// startup worker. Until then the worker's time is free: what it still
	// expects can be in the answer without holding it.
	AwaitAnswer    func(context.Context) error
	requireCurrent bool
}

// CurrentSubtitleSession revalidates viewer/session policy and gets the current
// selected options. Call it from a worker, never while holding a database fence.
func (b *Broker) CurrentSubtitleSession(ctx context.Context, a frontend.SessionAccess, id string) (PlayingSubtitleSession, error) {
	return b.currentSubtitleSession(ctx, a, id, false, false)
}

// RevalidateSubtitleSession preserves the original worker's admission phase.
func (b *Broker) RevalidateSubtitleSession(ctx context.Context, start PlayingSubtitleSession) (PlayingSubtitleSession, error) {
	return b.currentSubtitleSession(ctx, start.Access, start.ID, start.OnStartTrack != nil, start.requireCurrent)
}

func (b *Broker) currentSubtitleSession(ctx context.Context, a frontend.SessionAccess, id string, atStart, requireCurrent bool) (PlayingSubtitleSession, error) {
	s, v, err := b.access(ctx, a, id)
	if err != nil {
		return PlayingSubtitleSession{}, err
	}
	if v.ID != s.public.ViewerID || !b.currentMediaPolicy(ctx, v, s) {
		return PlayingSubtitleSession{}, core.ErrUnauthorized
	}
	if requireCurrent && !b.isCurrentStartedSource(s) {
		return PlayingSubtitleSession{}, core.ErrSourceChanged
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || ps.UserID != v.ID || ps.Key != s.public.Item || (ps.ViewerState != "playing" && !(atStart && ps.ViewerState == "")) {
		return PlayingSubtitleSession{}, core.ErrSourceChanged
	}
	revision := core.SourceRevision(ps)
	if revision == "" {
		return PlayingSubtitleSession{}, core.ErrSourceChanged
	}
	return PlayingSubtitleSession{Access: frontend.SessionAccess{Viewer: v, Device: s.public.Device, Protocol: s.public.Protocol}, ID: id, SourceID: s.playID, SourceRevision: revision, Item: s.public.Item, Options: s.opts, ManualSubtitle: s.manualSubtitle, requireCurrent: requireCurrent}, nil
}

// isCurrentStartedSource checks a session snapshot against the current owner.
func (b *Broker) isCurrentStartedSource(s *brokerSession) bool {
	return !s.live && !s.queued && !s.outgoing && s.format != "" &&
		b.owners.isCurrent(s.ownerSurface(), s.public.ViewerID, s.clientID, s.public.Item, s.playbackID, s.playID)
}

func (s *brokerSession) matchesMediaSource(handle string, defaultSource bool) bool {
	if defaultSource {
		return s.versionHandle == "" && s.detailSource == ""
	}
	if handle == "" {
		return true
	}
	return (s.versionHandle != "" && normalizeVersionHandle(handle) == s.versionHandle) ||
		(s.detailSource != "" && normalizeDetailSource(handle) == s.detailSource)
}

// enqueueSubtitleWork performs no network or SQL. It runs once per source generation of a broker
// session after accepted playing telemetry; a full worker window defers to the
// next report. Source lifetime fencing belongs to the worker's exact lease.
func (b *Broker) enqueueSubtitleWork(s *brokerSession) {
	b.abandonEarlyStartup(s.public.ID)
	b.startSubtitleWork(s, frontend.SessionAccess{Viewer: &core.Viewer{ID: s.public.ViewerID}, Device: s.public.Device, Protocol: s.public.Protocol}, "", nil, nil)
}

// listsSubtitlesAtStart reports whether the start looks for missing languages. A
// request that turned subtitles off wants none; one that named a track keeps it.
func (s *brokerSession) listsSubtitlesAtStart() bool {
	return !s.manualSubtitle || s.opts.SubtitleStream >= 0
}

const startupSubtitleWait = 300 * time.Millisecond

// PreferredSubtitleAtStart waits briefly for the shared worker. The worker
// keeps its own session lifetime and quota if the response has to leave first.
// A worker StartPreferredSubtitle began at Open is claimed here: its lookup
// already ran beside StartStream, and it publishes only once this opens its
// gate, after StartStream, under the same checks as a worker started here.
func (b *Broker) PreferredSubtitleAtStart(ctx context.Context, a frontend.SessionAccess, id, revision string) (core.StreamInfo, bool) {
	waitStarted := time.Now()
	early := b.takeEarlyStartup(id)
	if ctx.Err() != nil || a.Viewer == nil || a.Device.ID == "" || revision == "" || b.deps.OpenSubtitle == nil {
		b.abortEarlyStartup(early)
		return core.StreamInfo{}, false
	}
	b.mu.Lock()
	live := b.sessions[id]
	var s brokerSession
	if live != nil && !live.live && !live.queued && live.listsSubtitlesAtStart() && live.format != "" &&
		live.public.ViewerID == a.Viewer.ID && live.public.Device.ID == a.Device.ID && live.public.Protocol == a.Protocol {
		live.startupTextAllowed = frontend.StartupSubtitleSelectionAllowed(ctx)
		s = *live
	}
	b.mu.Unlock()
	if s.autoSubtitleIdentity == nil {
		b.abortEarlyStartup(early)
		return core.StreamInfo{}, false
	}
	var result chan struct{}
	if early != nil {
		if b.openEarlyStartup(early, &s, revision) {
			early.stopWatching()
			result = early.result
		} else {
			b.abortEarlyStartup(early)
		}
	}
	if s.manualSubtitle && (result == nil || !early.parked.Load()) {
		// The app named its track, so the answer waits for no look-up. A worker
		// that is still looking, or starts only now, lists what it finds on the
		// source; the next play has it.
		if result == nil {
			b.startSubtitleWork(&s, a, revision, make(chan struct{}, 1), nil)
		}
		b.logStartupWait(a, waitStarted, result != nil, "named_track")
		return core.StreamInfo{}, false
	}
	if track, ok := b.advertiseStartupSubtitle(ctx, &s, revision); ok {
		b.logStartupWait(a, waitStarted, result != nil, "track")
		return track, true
	}
	budget := b.deps.StartupSubtitleWait
	if budget <= 0 {
		budget = startupSubtitleWait
	}
	deadline := time.Now().Add(budget)
	absolute := frontend.StartupTrackWaitDeadline(ctx)
	if absolute.IsZero() && early != nil {
		absolute = early.deadline
	}
	extend := func() bool { return false }
	if !absolute.IsZero() && (b.deps.StartupSubtitleWait <= 0 || absolute.Before(deadline)) {
		deadline = absolute
		if searching := early; result != nil {
			extend = func() bool {
				later := searching.searchDeadline(absolute)
				if later.Equal(deadline) || !later.After(time.Now()) {
					return false
				}
				deadline = later
				return true
			}
			extend()
		}
	}
	wait, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if wait.Err() != nil {
		b.missStartupSubtitle(ctx, &s, revision)
		return core.StreamInfo{}, false
	}
	if result == nil {
		if early != nil {
			// The source or session changed since Open. The early worker
			// published nothing; let it leave the session's worker slot so
			// a worker for the current source can start as it did before.
			select {
			case <-early.result:
			case <-wait.Done():
			}
		}
		result = make(chan struct{}, 1)
		if !b.startSubtitleWork(&s, a, revision, result, nil) {
			// The existing worker may have published after the first check.
			track, ok := b.advertiseStartupSubtitle(ctx, &s, revision)
			b.logStartupWait(a, waitStarted, false, startupWaitOutcome(ok))
			return track, ok
		}
		early = nil
	}
	answered := func() bool {
		select {
		case <-result:
			return wait.Err() == nil
		case <-wait.Done():
			return false
		}
	}
	found := answered()
	if !found && ctx.Err() == nil && extend() {
		longer, stop := context.WithDeadline(ctx, deadline)
		defer stop()
		wait = longer
		found = answered()
	}
	if !found {
		b.missStartupSubtitle(ctx, &s, revision)
		b.logStartupWait(a, waitStarted, early != nil, "timeout")
		return core.StreamInfo{}, false
	}
	track, ok := b.advertiseStartupSubtitle(ctx, &s, revision)
	b.logStartupWait(a, waitStarted, early != nil, startupWaitOutcome(ok))
	return track, ok
}

// OfferedSubtitlesAtStart lists the provider subtitles on the session's current
// source. The play response adds those its plan lacks, never as the default.
func (b *Broker) OfferedSubtitlesAtStart(ctx context.Context, a frontend.SessionAccess, id, revision string) []core.StreamInfo {
	if ctx.Err() != nil || a.Viewer == nil || a.Device.ID == "" || revision == "" || b.deps.OpenSubtitle == nil {
		return nil
	}
	b.mu.Lock()
	live, playID := b.sessions[id], ""
	if live != nil && !live.live && !live.queued && live.listsSubtitlesAtStart() && live.format != "" &&
		live.public.ViewerID == a.Viewer.ID && live.public.Device.ID == a.Device.ID && live.public.Protocol == a.Protocol {
		playID = live.playID
	}
	b.mu.Unlock()
	if playID == "" {
		return nil
	}
	ps, ok := b.deps.Playback.Session(playID)
	if !ok || ps == nil || core.SourceRevision(ps) != revision {
		return nil
	}
	var offers []core.StreamInfo
	for _, st := range ps.Info.Streams {
		if st.Type != "subtitle" || !st.External || !strings.HasPrefix(st.ExternalURL, subtitles.URLPrefix) {
			continue
		}
		offer := copyStream(st)
		offer.ExternalURL, offer.Default = "", false
		offers = append(offers, offer)
	}
	return offers
}

var _ frontend.StartupSubtitleLister = (*Broker)(nil)

// StartListedSubtitle begins the fetch of an offer that is listed in another
// language than the viewer's first one, so that the next play has the file. It
// follows the checks of the first language's track: the app takes a subtitle
// file beside the video, the play's delivery allows one, and none is burned in.
// manual says that the viewer chose the title's subtitle by hand. With
// subtitles turned off, nothing is fetched until the viewer picks the track.
func (b *Broker) StartListedSubtitle(start PlayingSubtitleSession, id string, manual bool) bool {
	if !subtitles.IsPreparedTrack(id) {
		return false
	}
	b.mu.Lock()
	live := b.sessions[start.ID]
	fetch := live != nil && live.playID == start.SourceID && live.startupTextAllowed &&
		!((manual || live.manualSubtitle) && live.opts.SubtitleStream < 0) &&
		!live.decision.BurnSubtitles && acceptsPreparedSubtitle(live.caps)
	b.mu.Unlock()
	if fetch {
		b.startPreparedSubtitle(start.SourceID, start.SourceRevision, id)
	}
	return fetch
}

type startupSubtitle struct {
	revision string
	track    core.StreamInfo
}

func (b *Broker) advertiseStartupSubtitle(ctx context.Context, s *brokerSession, revision string) (core.StreamInfo, bool) {
	epoch := b.subtitleSourceEpoch(s.playID)
	b.mu.Lock()
	live := b.sessions[s.public.ID]
	if live == nil || live.autoSubtitleIdentity != s.autoSubtitleIdentity || live.playID != s.playID || live.manualSubtitle ||
		epoch == 0 || live.subtitleStartEpoch != epoch || live.startupSubtitle == nil || live.startupSubtitle.revision != revision {
		b.mu.Unlock()
		return core.StreamInfo{}, false
	}
	track := copyStream(live.startupSubtitle.track)
	selectTrack := !subtitles.IsPreparedTrack(track.ExternalURL) ||
		selectsPreparedSubtitle(track, live.caps) && frontend.StartupSubtitleSelectionAllowed(ctx)
	live.startupSubtitleID = track.ExternalURL
	track.ExternalURL = ""
	track.Default = false
	// Keep any subtitle already burned into the video.
	if selectTrack && !live.decision.BurnSubtitles {
		track.Default = true
		// The client's echo of the answer's default is routine telemetry.
		live.opts.SubtitleStream = track.Index
	}
	preparedID := live.startupSubtitleID
	b.mu.Unlock()
	if track.Default && subtitles.IsPreparedTrack(preparedID) {
		b.startPreparedSubtitle(s.playID, revision, preparedID)
	}
	return track, true
}

// missStartupSubtitle notes that the play answer left without the startup
// track. An offer found from now on is fetched, so the next play has the file.
func (b *Broker) missStartupSubtitle(ctx context.Context, s *brokerSession, revision string) {
	if ctx.Err() != nil || !frontend.StartupSubtitleSelectionAllowed(ctx) {
		return
	}
	b.mu.Lock()
	live := b.sessions[s.public.ID]
	if live == nil || live.autoSubtitleIdentity != s.autoSubtitleIdentity || live.playID != s.playID {
		b.mu.Unlock()
		return
	}
	live.startupMissed = true
	id := live.missedStartupOfferLocked(revision)
	b.mu.Unlock()
	b.startPreparedSubtitle(s.playID, revision, id)
}

// missedStartupOfferLocked returns the offer the play answer would have
// selected had it been found in time, or "".
func (s *brokerSession) missedStartupOfferLocked(revision string) string {
	if !s.startupMissed || s.manualSubtitle || s.decision.BurnSubtitles || s.startupSubtitle == nil || s.startupSubtitle.revision != revision {
		return ""
	}
	track := s.startupSubtitle.track
	if !subtitles.IsPreparedTrack(track.ExternalURL) || !selectsPreparedSubtitle(track, s.caps) {
		return ""
	}
	return track.ExternalURL
}

func (b *Broker) startPreparedSubtitle(playID, revision, id string) {
	if id != "" && b.deps.StartPreparedSubtitle != nil {
		b.deps.StartPreparedSubtitle(playID, revision, id)
	}
}

func selectsPreparedSubtitle(track core.StreamInfo, caps core.ClientCaps) bool {
	return track.Default && acceptsPreparedSubtitle(caps)
}

func acceptsPreparedSubtitle(caps core.ClientCaps) bool {
	if caps.Profiles == nil || caps.Profiles.Subtitles == nil {
		return true
	}
	return slices.ContainsFunc(caps.Profiles.Subtitles, func(profile core.ClientSubtitleProfile) bool {
		switch strings.ToLower(profile.Format) {
		case "", "srt", "subrip", "vtt", "webvtt":
			return strings.EqualFold(profile.Method, "external")
		}
		return false
	})
}

func (b *Broker) subtitleSourceEpoch(playID string) uint64 {
	if source, ok := b.deps.Playback.(interface{ SubtitleSourceEpoch(string) uint64 }); ok {
		return source.SubtitleSourceEpoch(playID)
	}
	return 1
}

// startSubtitleWork admits one worker for the session. A startup worker has a
// result channel; an early one (begun at Open) also holds its publication
// until the wait point, which then records the startup epoch.
func (b *Broker) startSubtitleWork(s *brokerSession, access frontend.SessionAccess, revision string, result chan struct{}, early *earlyStartupSubtitle) bool {
	if b.deps.OnActualPlaying == nil {
		return false
	}
	atStart := result != nil
	epoch := b.subtitleSourceEpoch(s.playID)
	b.mu.Lock()
	current := b.sessions[s.public.ID]
	if b.closed || current == nil || current.autoSubtitleIdentity == nil || current.autoSubtitleIdentity != s.autoSubtitleIdentity || current.playID != s.playID || current.public.StartedAt != s.public.StartedAt || current.autoSubtitleQueued || epoch == 0 || current.autoSubtitleEpoch == epoch || (atStart && current.subtitleStartEpoch == epoch) || b.autoSubtitleRunning >= 2 {
		b.mu.Unlock()
		return false
	}
	ctx, cancel := context.WithCancel(context.Background())
	current.autoSubtitleQueued = true
	if early != nil {
		early.session, early.epoch, early.cancel = current, epoch, cancel
		current.startupEarly = early
	} else if atStart {
		current.subtitleStartEpoch = epoch
		current.startupSubtitle, current.startupMissed = nil, false
	} else {
		current.autoSubtitleEpoch = epoch
	}
	current.autoSubtitleCancel = cancel
	b.autoSubtitleRunning++
	b.autoSubtitleWG.Add(1)
	b.mu.Unlock()
	go func() {
		defer b.autoSubtitleWG.Done()
		if atStart {
			defer close(result)
		}
		defer cancel()
		defer func() {
			b.mu.Lock()
			b.autoSubtitleRunning--
			if live := b.sessions[s.public.ID]; live == current {
				live.autoSubtitleQueued = false
			}
			b.mu.Unlock()
		}()
		if early != nil {
			defer func() {
				if ctx.Err() != nil {
					early.finished(b, "cancelled")
				} else {
					early.finished(b, "no_track")
				}
			}()
		}
		b.awaitQueuedSubtitleIntent(ctx, s.public.ViewerID, s.public.Item)
		snapshot, err := b.currentSubtitleSession(ctx, access, s.public.ID, atStart, !atStart && revision != "")
		if err == nil && snapshot.SourceID == s.playID && (revision == "" || snapshot.SourceRevision == revision) {
			if atStart {
				snapshot.OnStartTrack = func(track core.StreamInfo) {
					missed := ""
					b.mu.Lock()
					if live := b.sessions[s.public.ID]; live == current && live.autoSubtitleIdentity == s.autoSubtitleIdentity && live.playID == s.playID && !live.manualSubtitle {
						live.startupSubtitle = &startupSubtitle{revision: revision, track: copyStream(track)}
						missed = live.missedStartupOfferLocked(revision)
					}
					b.mu.Unlock()
					b.startPreparedSubtitle(s.playID, revision, missed)
					result <- struct{}{}
				}
				if early != nil {
					snapshot.OnStartSearch = func(began time.Time) { early.searching.Store(&began) }
					snapshot.AwaitPublication = early.awaitGate(b, "track_ready")
					snapshot.AwaitAnswer = early.awaitGate(b, "answer_pending")
				}
			}
			b.deps.OnActualPlaying(ctx, b, snapshot)
		}
	}()
	return true
}
