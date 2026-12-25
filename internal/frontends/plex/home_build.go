package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

const (
	// homeBuildSlots is how many Home screens are built for clients at once, as
	// for the other protocols. It is less than PostgreSQL's catalogue pool, so
	// lists always find a place beside a slow build.
	homeBuildSlots = 3
	// homeViewerBuilds is how many of them one viewer's apps may take.
	homeViewerBuilds = 2
	// homeBehindBuilds is how many builds may go on that nobody waits for. They
	// use a place that people leave free, and give it back between two rows.
	homeBehindBuilds = 1
	// homeCutAfter is how long a request waits for the whole screen. The apps ask
	// for Home when it is opened: rows that are missing then stay away until it is
	// opened again, but a whole answer that comes late still gets on the page. After
	// that a build that is not done answers with the rows it has, and goes on with
	// the whole screen.
	homeCutAfter = 13 * time.Second
	// homeCutBefore is the time left then for the answer itself.
	homeCutBefore = 2 * time.Second
	// homeBuildCeiling ends a build that can no longer be of use. The time it
	// lets others go first does not count, up to homeMaxStale.
	homeBuildCeiling = 5 * time.Minute
	// homeLongBuild is the time after which a build is not made again for a change
	// that came meanwhile.
	homeLongBuild = 2500 * time.Millisecond
	// homeCheckPatience is how long the check of a stored screen may take before a
	// new one is begun beside it.
	homeCheckPatience = 250 * time.Millisecond
	// homeBriefPatience is how long a request waits for a new screen when something
	// is missing on the stored one, or the viewer has watched something. The rows that
	// tell of it are new anyway (shownNow). The marks on other cards are not.
	homeBriefPatience = 500 * time.Millisecond
	// homeOwnPatience is the same after another change the viewer or the owner made,
	// such as their watchlist, and for a screen that is older than homeUnchecked:
	// somebody who opens Plex once a day would always see the one of yesterday.
	homeOwnPatience = time.Second
	// homeOldest is the oldest screen that may be shown while a new one is built.
	// Nobody builds one while nobody asks: for somebody who opens Home once a day,
	// or at the weekend, there is no other.
	homeOldest = 8 * 24 * time.Hour
)

// homeShape is one kind of Home request: its cache key and how to build it.
type homeShape struct {
	key, route string
	build      homeBuildFunc
	last       *homeEntry        // the stored screen
	checked    <-chan *homeEntry // what of last can be shown, if that is asked already
}

// strictHomeInputs say what a viewer may or wants to see. A screen from before a
// change to one of them is never shown again. "sections", "policy" and "titles" are
// not among them: they count every change to a title of the whole catalogue. The
// titles of a screen are asked for again instead, for a viewer whom such a change
// can concern.
var strictHomeInputs = []string{"restricted", "viewer rules", "grants", "accounts", "account", "delegated", "libraries",
	"safety", "hidden", "not interested", "settings", "rights"}

// ownHomeInputs are the other changes that somebody made and looks for.
var ownHomeInputs = []string{"watchlist", "favorites", "playlists", "layout"}

// watchedInputs change with everything the viewer watches.
var watchedInputs = []string{"watched", "pending watch", "playhead", "playing"}

// briefHomeInputs are changes somebody may have made, but Ether makes them too.
var briefHomeInputs = []string{"episode order", "play versions", "collection"}

// lossHomeInputs change when a title can no longer be played.
var lossHomeInputs = []string{"withdrawn", "availability", "plugin sync"}

func changedAny(changed, names []string) bool {
	return slices.ContainsFunc(changed, func(name string) bool { return slices.Contains(names, name) })
}

// availabilityChecks are the checks of a stored screen that only ask whether
// titles can be played, or whether more rows are ready. Any other may be about
// what the viewer may see.
var availabilityChecks = []string{"(*Catalog).browseEvidenceRevision.", "(*Catalog).conservativeEvidenceRevision.", "(*Catalog).trackBrowseGate", "(*Expiry).responseChecks."}

// onlyChecks reports that no other check than those of names failed.
func onlyChecks(failed []string, names ...string) bool {
	return !slices.ContainsFunc(failed, func(check string) bool {
		return !slices.ContainsFunc(names, func(name string) bool { return strings.Contains(check, name) })
	})
}

// homeUse says how a request may use a stored screen.
type homeUse struct {
	asIs  bool          // nothing on it has to be asked for again
	wait  time.Duration // how long a new one is waited for first
	renew bool          // a new one is built behind it
}

// use reports whether a stored screen can be shown, whatever its age, and how. All
// other changes are what Ether has worked out for anybody since. Nobody looks for
// that, so nobody waits for it: the next screen has it. When it cannot be shown, no
// says why.
func (e *homeEntry) use(ctx context.Context, now homeStamp, clock time.Time) (use homeUse, no string) {
	age := time.Since(e.builtAt)
	changed, failed := changedHomeInputs(e.hard, now, e.pluginItems), e.checks.Failed(ctx)
	expired := !responseexpiry.Valid(e.until, clock)
	if e.outcome != homeComplete {
		if e.outcome != homeEmpty || expired || len(changed)+len(failed) > 0 || age >= homeMaxStale {
			return use, "empty"
		}
		return homeUse{asIs: true, renew: age >= homeRefreshAfter}, ""
	}
	titles := e.hard.titles != now.titles
	loss := now.titles == "" && changedAny(changed, lossHomeInputs)
	switch {
	case e.hard.rights != now.rights || changedAny(changed, strictHomeInputs):
		return use, "rights"
	case age > homeOldest:
		return use, "age"
	case !onlyChecks(failed, availabilityChecks...):
		return use, "check"
	case (titles || loss || age > homeUnchecked) && !e.shows.collected:
		return use, "not known what it shows"
	case titles && e.shows.unknown != "":
		return use, "not known whose is " + e.shows.unknown
	}
	switch {
	case changedAny(changed, ownHomeInputs):
		use.wait = homeOwnPatience
	case changedAny(changed, watchedInputs), changedAny(changed, briefHomeInputs), e.partial && (expired || len(changed)+len(failed) > 0):
		use.wait = homeBriefPatience
	}
	if age > homeUnchecked {
		use.wait = homeOwnPatience
	}
	use.asIs = use.wait == 0 && !titles && !loss && !expired
	// A film that a plugin takes out of its lists can still be played, so the check
	// leaves it on the stored screen.
	use.renew = age >= homeRefreshAfter || expired && !e.late || slices.Contains(changed, "plugin sync")
	return use, ""
}

// begunBefore reports whether somebody has made a change since s, or a title was
// withdrawn, that a request with now must see. What else is new is not waited for: a
// screen that is on its way is the newest there is.
func (s homeStamp) begunBefore(now homeStamp) bool {
	changed := changedHomeInputs(s, now, false)
	return changedAny(changed, ownHomeInputs) || changedAny(changed, watchedInputs) || changedAny(changed, briefHomeInputs) ||
		now.titles == "" && changedAny(changed, lossHomeInputs)
}

// homeWork builds one screen for the clients that wait for it. It belongs to
// the server: a request that runs out of time leaves it running, and the next
// one of the same shape waits for the same build instead of beginning again.
type homeWork struct {
	hard    homeStamp
	cancel  context.CancelFunc
	viewer  int64
	small   bool      // one row: it has places of its own
	waiting int       // guarded by homeCache.mu
	until   time.Time // likewise: when the last of its clients gives up

	// part is the first rows of a screen that takes long. It is written before
	// parted closes, and never stored.
	part   *homeResult
	parted chan struct{}

	homeResult // written before done closes
	took       time.Duration
	done       chan struct{}
}

type homeResult struct {
	e          *homeEntry
	b          homeBuild
	err        error // the screen could not be built or encoded
	versionErr error
	unread     bool // some of its rows could not be read
	revoked    bool // the viewer's rights changed while it was built
	revokedBy  []string
	// submitRatings runs once, after the first response.
	submitRatings func()
}

// checkHome asks beside the request what of a stored screen can be shown.
func (s *Server) checkHome(r *http.Request, e *homeEntry, now homeStamp) <-chan *homeEntry {
	pr, shown := *FromContext(r.Context()), make(chan *homeEntry, 1)
	r = r.WithContext(withRequest(r.Context(), &pr))
	s.wg.Go(func() { shown <- s.shownNow(r, &pr, e, now) })
	return shown
}

// serveHomeBuild answers a request for which no stored screen can be shown as it is.
func (s *Server) serveHomeBuild(w http.ResponseWriter, r *http.Request, shape homeShape, rev frontend.HomeRevision, hard homeStamp) {
	ctx := r.Context()
	pr := FromContext(ctx)
	// The build takes an admission of its own.
	frontend.ReleaseCatalogueViewer(ctx)
	last, checked := shape.last, shape.checked
	var ask, patience, due, late <-chan time.Time
	var dueAt time.Time
	if end, ok := ctx.Deadline(); ok {
		whole := homeWholeWithin(time.Until(end))
		dueAt = time.Now().Add(whole)
		timer := time.NewTimer(whole)
		defer timer.Stop()
		due = timer.C
	}
	if last != nil && checked == nil {
		if use, no := s.homeUse(ctx, last, hard); no == "" {
			// It is asked for in time, but not if a new one is quicker.
			begin, end := time.NewTimer(use.wait-homeCheckPatience), time.NewTimer(use.wait)
			defer begin.Stop()
			defer end.Stop()
			ask, patience = begin.C, end.C
		} else {
			last = nil
		}
	}
	restamp := func() (err error) {
		fresh := reqmemo.Detach(ctx)
		if rev, _, err = s.homePageRevision(fresh, pr.User); err == nil {
			hard = s.homeResponseStamps(fresh, pr, rev, shape.route)
		}
		return err
	}
	// serve shows what the check of the stored screen has left of it. The rights may
	// have changed while the request waited.
	serve := func(shown *homeEntry) (done bool) {
		if shown == nil {
			last, checked, ask, patience = nil, nil, nil, nil
			return false
		}
		if err := restamp(); err != nil {
			s.writeErr(w, r, err)
			return true
		}
		if _, no := s.homeUse(ctx, last, hard); no != "" {
			last, checked, ask, patience = nil, nil, nil, nil
			return false
		}
		s.writeStoredHome(w, r, shown)
		return true
	}
	serveLast := func() bool {
		if last == nil {
			return false
		}
		if checked == nil {
			checked = s.checkHome(r, last, hard)
		}
		return serve(<-checked)
	}
	var work, outdated *homeWork // the first rows of outdated are not for this request
	var short *homeWork          // done, but some of its rows were not ready
	over, pause := due == nil, homeRowsPause
	for {
		work = s.homeWork(r, shape, rev, hard)
		if work == nil {
			writeHTTPError(w, http.StatusServiceUnavailable) // closing
			return
		}
		waited := true // since before the first rows were ready
		select {
		case <-work.parted:
			waited = false
		default:
		}
		var part *homeResult
		var finished, broken bool // broken: or its rows are not ready
	wait:
		for {
			var ready <-chan *homeEntry // once its time has come
			if patience == nil {
				ready = checked
			}
			var parted <-chan struct{} // likewise
			if over && work != outdated {
				parted = work.parted
			}
			select {
			case <-work.done:
				failed := errors.Join(work.err, work.b.err)
				finished = failed == nil && !work.revoked
				// The first rows are better than an error, unless it is about rights.
				if broken = failed != nil && (homeRowUnread(work.b.err) || errors.Is(work.b.err, context.Canceled)); broken && work != outdated {
					part = work.part
				}
				broken = broken || work.b.partial && last != nil && !last.partial && !changedAny(changedHomeInputs(last.hard, hard, false), ownHomeInputs)
				break wait
			case <-parted:
				part = work.part
				break wait
			case <-due:
				over, due, patience = true, nil, nil
				if short != nil {
					// The next one was begun because more rows are ready. It is seconds
					// from its end, and nobody asks again for the rows it has.
					late = time.After(homeLateRows)
					continue
				}
				if last != nil && checked == nil {
					checked = s.checkHome(r, last, hard)
				}
			case <-late:
				break wait
			case <-ask:
				ask, checked = nil, s.checkHome(r, last, hard)
			case <-patience:
				patience = nil
			case shown := <-ready:
				if serve(shown) {
					s.leaveHomeWork(work)
					return
				}
			case <-ctx.Done():
				s.leaveHomeWork(work)
				return
			}
		}
		s.leaveHomeWork(work)
		// A whole screen from before is better than a part of the new one, and than one
		// whose rows are not ready.
		if (part != nil || broken || short != nil && over) && serveLast() {
			return
		}
		if late = nil; short != nil && over {
			// Of two short ones the one with more rows is shown.
			if part == nil && finished {
				part = &work.homeResult
			}
			if part != nil && len(part.b.mc.Hub) > len(short.b.mc.Hub) {
				short = &homeWork{hard: work.hard, homeResult: *part}
			}
			part = nil
		}
		switch {
		case short != nil && (over || broken):
			over = true
		case part != nil:
			if err := restamp(); err != nil {
				s.writeErr(w, r, err)
				return
			}
			// Who comes later is told apart as for a stored screen.
			if of := part.e; of.hard.rights == hard.rights && (waited || of.hard.titles == hard.titles &&
				responseexpiry.Valid(of.until, s.now()) && onlyChecks(of.checks.Failed(ctx), availabilityChecks...)) {
				writeHomePartialHeaders(w)
				s.writeHomeEntry(w, r, part.e)
				return
			}
			outdated = work
			continue
		case work.revoked:
			// What this viewer may see changed meanwhile. Nobody gets that screen.
			short = nil
			if err := restamp(); err != nil {
				s.writeErr(w, r, err)
				return
			}
			continue
		case work.hard.begunBefore(hard) && work.took < homeLongBuild:
			continue // it began before a change this request must see
		case errors.Join(work.err, work.b.err) != nil || !s.homeCache().noteShort(shape.key, work.b.awaited || work.unread) || over:
			short = nil
		default:
			// Rows are missing that may be there in time. Those of a plugin have had
			// their time: one that is stuck must not keep the others.
			if short == nil || len(work.b.mc.Hub) >= len(short.b.mc.Hub) {
				short = work
				publishHomePartial(r, work.e.body)
			}
			if work.unread {
				pause = max(pause, homeUnreadPause)
			}
			if !work.unread && !dueAt.IsZero() {
				// What is ready near the end must not wait until it is over.
				pause = max(homeRowsPause, min(pause, time.Until(dueAt)/8))
			}
			if homeRowsReady(ctx, work, pause, due) {
				pause *= 2
				continue
			}
			over = true
		}
		if short == nil {
			break
		}
		// They were not. The rights may have changed since.
		if err := restamp(); err != nil {
			s.writeErr(w, r, err)
			return
		}
		if short.hard.rights == hard.rights {
			work = short
			break
		}
		short = nil
	}
	e, b := work.e, work.b
	pr.versionErr = work.versionErr
	if b.err != nil {
		writePluginShelfError(w, b.err)
		return
	}
	if errors.Is(work.err, context.Canceled) || errors.Is(work.err, context.DeadlineExceeded) {
		w.Header().Set("Retry-After", "1")
		writeHTTPError(w, http.StatusServiceUnavailable)
		return
	}
	if work.err != nil {
		s.log.Error("build Home", "path", r.URL.Path, "err", work.err)
		writeHTTPError(w, http.StatusInternalServerError)
		return
	}
	publishHomePartial(r, e.body)
	if b.short() {
		writeHomePartialHeaders(w)
	}
	if s.writeHomeEntry(w, r, e) {
		work.submitRatings()
	}
}

const (
	// homeRowsPause is how long the rows that a screen lacks are given before it is
	// built again. It doubles each time.
	homeRowsPause = 250 * time.Millisecond
	// homeLateRows is how much longer than for a whole screen the next build is waited
	// for when there is a short one.
	homeLateRows = time.Second
	// homeUnreadPause is the same when they could not be read. Nobody tells when they
	// can.
	homeUnreadPause = 2 * time.Second
)

// short reports a screen that lacks rows.
func (b homeBuild) short() bool { return b.skipCache || b.partial || b.outcome == homeFailed }

// homeRowsReady waits until more of the rows that a screen lacks may be ready. It
// returns false when the time is up.
func homeRowsReady(ctx context.Context, work *homeWork, pause time.Duration, due <-chan time.Time) bool {
	least := time.After(pause)
	poll := time.NewTicker(homeRowsPause)
	defer poll.Stop()
	for waited := false; ; {
		select {
		case <-least:
			waited = true
		case <-poll.C:
		case <-due:
			return false
		case <-ctx.Done():
			return false
		}
		if waited && (work.unread || !work.e.checks.Valid(ctx)) {
			return true
		}
	}
}

// writeStoredHome answers with a screen that was built for an earlier request.
func (s *Server) writeStoredHome(w http.ResponseWriter, r *http.Request, e *homeEntry) {
	if e.partial {
		writeHomePartialHeaders(w)
	}
	s.writeHomeEntry(w, r, e)
}

func (s *Server) writeHomeEntry(w http.ResponseWriter, r *http.Request, e *homeEntry) bool {
	pr := FromContext(r.Context())
	written := s.writeBody(w, r, http.StatusOK, e.body, e.gz, e.offset, e.total)
	s.recordCompactImpressions(pr, s.hubContext(pr, e.section), e.impressions)
	s.warmKey(r.Context(), pr, e.warm)
	return written
}

// homeWork returns the running build of this shape, or starts one. It returns
// nil when the server is closing.
func (s *Server) homeWork(r *http.Request, shape homeShape, rev frontend.HomeRevision, hard homeStamp) *homeWork {
	c := s.homeCache()
	until, _ := r.Context().Deadline()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil
	}
	if work := c.builds[shape.key]; work != nil {
		// Only a change to what the viewer may see counts here. Any other comes
		// during every build on a slow disk or a busy server, and none would ever
		// finish. Titles that changed are asked for again at its end (homePass).
		if !changedAny(changedHomeInputs(work.hard, hard, false), strictHomeInputs) {
			work.waiting++
			if until.After(work.until) {
				work.until = until
			}
			return work
		}
		if work.waiting == 0 {
			work.cancel() // nobody may be given it any more
		}
	}
	// Everything the request carried stays, but its end: the build has its own.
	pr := *FromContext(r.Context())
	if end, ok := r.Context().Deadline(); ok {
		// Only slow plugin shelves are left out in time for this request.
		if at, _ := r.Context().Value(pluginHomeDeadlineKey{}).(time.Time); end.Add(-pluginShelfHomeWriteMargin).Before(at) {
			r = r.WithContext(context.WithValue(r.Context(), pluginHomeDeadlineKey{}, end.Add(-pluginShelfHomeWriteMargin)))
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), homeMaxStale)
	ctx = perftrace.WithRequest(reqmemo.With(withRequest(ctx, &pr)), nil)
	work := &homeWork{hard: hard, cancel: cancel, viewer: pr.User.ID, small: shape.route == continueHomeRoute, waiting: 1, until: until, parted: make(chan struct{}), done: make(chan struct{}),
		homeResult: homeResult{submitRatings: func() {}}}
	c.builds[shape.key] = work
	c.generation++
	tmpl, prc := detachedTemplate(r, &pr)
	entry := homeEntry{key: shape.key, route: shape.route, hard: hard, generation: c.generation, smallHost: frontend.SmallHostHomeRead(ctx),
		scope: frontend.SectionHubScopeFrom(ctx), build: shape.build, tmpl: tmpl, pr: prc}
	c.activity.Add()
	s.wg.Add(1)
	measured := perftrace.BeginBackgroundWork(ctx)
	go func() {
		defer s.wg.Done()
		defer measured()
		defer c.activity.Done()
		defer cancel()
		defer context.AfterFunc(s.ctx, cancel)()
		if begin := s.getHost().BeginPageBuild; begin != nil {
			defer begin()()
		}
		s.runHomeWork(ctx, work, entry, rev)
	}()
	return work
}

func (s *Server) leaveHomeWork(work *homeWork) {
	c := s.homeCache()
	c.mu.Lock()
	work.waiting--
	c.mu.Unlock()
}

// enter waits for a place to build in. People come first, in the order they came:
// a build that nobody waits for never keeps one of them waiting, and the apps of
// one viewer leave room for everybody else.
func (c *homeCache) enter(ctx context.Context, work *homeWork) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.line = append(c.line, work)
	defer func() { c.line = slices.DeleteFunc(c.line, func(w *homeWork) bool { return w == work }) }()
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for !c.nextLocked(work) {
		c.mu.Unlock()
		select {
		case <-poll.C:
		case <-ctx.Done():
		}
		c.mu.Lock()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	c.building[work] = true
	return nil
}

// nextLocked reports whether it is work's turn: there is a place for it, and
// none who came earlier could take it.
func (c *homeCache) nextLocked(work *homeWork) bool {
	if !c.fitsLocked(work) {
		return false
	}
	for _, earlier := range c.line {
		if earlier == work {
			break
		}
		if earlier.waiting > 0 && earlier.small == work.small && c.fitsLocked(earlier) {
			return false
		}
	}
	return true
}

func (c *homeCache) fitsLocked(work *homeWork) bool {
	var people, own, behind int
	for w := range c.building {
		switch {
		case w.small != work.small:
			// An app asks for Home and for Continue Watching at once.
		case w.waiting == 0:
			behind++
		case w.viewer == work.viewer:
			own++
			people++
		default:
			people++
		}
	}
	if work.waiting > 0 {
		return people < homeBuildSlots && own < homeViewerBuilds
	}
	return people+behind < homeBuildSlots && behind < homeBehindBuilds &&
		!slices.ContainsFunc(c.line, func(w *homeWork) bool { return w.waiting > 0 })
}

// cutAt is when a build that begins now answers with the rows it has.
func (c *homeCache) cutAt(work *homeWork, now time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if left := work.until.Sub(now); left > 0 {
		return now.Add(homeWholeWithin(left))
	}
	return now.Add(homeCutAfter)
}

// homeWholeWithin is how long the whole screen is waited for when this much time is
// left.
func homeWholeWithin(left time.Duration) time.Duration {
	return min(homeCutAfter, left-min(homeCutBefore, left/4))
}

func (c *homeCache) leave(work *homeWork) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.building, work)
}

// homeClock ends a build after homeBuildCeiling of work.
type homeClock struct {
	left  time.Duration
	since time.Time
	timer *time.Timer
	end   context.CancelFunc
}

func newHomeClock(end context.CancelFunc) *homeClock {
	k := &homeClock{left: homeBuildCeiling, end: end}
	k.run()
	return k
}

func (k *homeClock) run() {
	k.since, k.timer = time.Now(), time.AfterFunc(k.left, k.end)
}

func (k *homeClock) stop() {
	k.timer.Stop()
	k.left = max(0, k.left-time.Since(k.since))
}

type homeStepsKey struct{}

// homeSteps lets the build of a screen stop between two rows.
type homeSteps struct {
	c            *homeCache
	work         *homeWork
	clock        *homeClock
	started, end time.Time   // no end: the whole screen
	painted      atomic.Bool // the first rows
	cut          atomic.Bool
}

// partEnd is when the reads of a part that begins now end. A part begins before the
// screen has to go out, and has half of the time that is left then for the answer. While
// no row is painted some time stays for the first ones: without them there is no answer.
func (h *homeSteps) partEnd() time.Time {
	all := h.end.Sub(h.started)
	if !h.painted.Load() {
		return h.started.Add(all * 3 / 4)
	}
	return h.end.Add(min(homeCutBefore, all/3) / 2)
}

// homeStep is called before each part of a screen that can be left out. A build
// that nobody waits for lets people go first here. It returns false once the
// screen has to be shown as it is.
func homeStep(ctx context.Context) bool {
	steps, ok := ctx.Value(homeStepsKey{}).(*homeSteps)
	if !ok {
		return true
	}
	steps.c.mu.Lock()
	unwanted := steps.work.waiting == 0
	steps.c.mu.Unlock()
	if unwanted {
		// The place and the viewer's admission both go back.
		steps.clock.stop()
		_ = frontend.DuringPublicationWait(ctx, func() error {
			steps.c.leave(steps.work)
			return steps.c.enter(ctx, steps.work)
		})
		steps.clock.run()
	}
	if ctx.Err() != nil || !steps.end.IsZero() && !time.Now().Before(steps.end) {
		steps.cut.Store(true)
		return false
	}
	return true
}

// homePart is homeStep with a context for the reads of that part, which ends in time
// for the screen (homeSteps.partEnd): one read of a cold disk can last longer than all
// that is left. done reports whether the part was read to its end. One that was not is
// left out as a whole, as if it had never begun, with what it says about the screen:
// the rows that are shown are right for whoever comes next as well.
func homePart(ctx context.Context) (part context.Context, done func() bool, ok bool) {
	whole := func() bool { return true }
	if !homeStep(ctx) {
		return ctx, whole, false
	}
	steps, _ := ctx.Value(homeStepsKey{}).(*homeSteps)
	if steps == nil || steps.end.IsZero() {
		return ctx, whole, true
	}
	part, cancel := context.WithDeadline(ctx, steps.partEnd())
	part, _, keep := responseexpiry.Fork(part)
	return part, func() bool {
		defer cancel()
		if part.Err() != nil {
			steps.cut.Store(true)
			return false
		}
		keep()
		return true
	}, true
}

// homeLateRow is a row that is prepared and painted together with the first ones, and
// that may be left out. It ends like a part (homePart), but alone: the rows beside it
// stay.
type homeLateRow struct {
	steps *homeSteps
	ended context.Context
	end   context.CancelFunc
	timer *time.Timer
	keep  []func()
}

// newHomeLateRow returns nil for a build that nobody waits for.
func newHomeLateRow(ctx context.Context) *homeLateRow {
	steps, _ := ctx.Value(homeStepsKey{}).(*homeSteps)
	if steps == nil || steps.end.IsZero() {
		return nil
	}
	l := &homeLateRow{steps: steps}
	l.ended, l.end = context.WithCancel(context.WithoutCancel(ctx))
	l.timer = time.AfterFunc(time.Until(steps.partEnd()), l.end)
	return l
}

// context is ctx for the reads of the row.
func (l *homeLateRow) context(ctx context.Context) context.Context {
	if l == nil {
		return ctx
	}
	ctx, cancel := context.WithCancel(ctx)
	context.AfterFunc(l.ended, cancel)
	ctx, _, keep := responseexpiry.Fork(ctx)
	l.keep = append(l.keep, keep)
	return ctx
}

// prepared reports whether the row is prepared. Until the first ones are painted no time
// runs against it any more.
func (l *homeLateRow) prepared() bool {
	if l == nil || l.timer.Stop() {
		return true
	}
	l.steps.cut.Store(true)
	return false
}

// goOn gives the row the time that is left once the first ones are painted. All it needs
// is there by then, also when the reads that the rows share took until the end. So it is
// not asked whether the time is up, and it has a moment at least.
func (l *homeLateRow) goOn() {
	if l.ended.Err() == nil {
		l.timer.Reset(max(time.Until(l.steps.partEnd()), homeLastPaint))
	}
}

// homeLastPaint is how long a row that is prepared may take to be painted at least.
const homeLastPaint = 250 * time.Millisecond

// done reports whether the row was read to its end. It is called after painting, which
// still uses the context that the row was prepared with.
func (l *homeLateRow) done() bool {
	if l == nil {
		return true
	}
	defer l.end()
	if l.timer.Stop(); l.ended.Err() != nil {
		l.steps.cut.Store(true)
		return false
	}
	for _, keep := range l.keep {
		keep()
	}
	return true
}

// homeRowsPainted tells that the first rows are there.
func homeRowsPainted(ctx context.Context) {
	if steps, ok := ctx.Value(homeStepsKey{}).(*homeSteps); ok {
		steps.painted.Store(true)
	}
}

// homeIsSlow reports a build that has used a good part of its time.
func homeIsSlow(ctx context.Context) bool {
	steps, ok := ctx.Value(homeStepsKey{}).(*homeSteps)
	return ok && !steps.end.IsZero() && time.Since(steps.started) > steps.end.Sub(steps.started)/4
}

// homeFirstRowsApart is the time after which the first rows are painted by themselves.
// Together with the others they would share their reads.
const homeFirstRowsApart = 500 * time.Millisecond

// homePaintsApart reports a build that somebody waits for, and that is not a quick one.
func homePaintsApart(ctx context.Context) bool {
	steps, ok := ctx.Value(homeStepsKey{}).(*homeSteps)
	return ok && !steps.end.IsZero() && time.Since(steps.started) > homeFirstRowsApart
}

func (s *Server) runHomeWork(ctx context.Context, work *homeWork, entry homeEntry, rev frontend.HomeRevision) {
	c := s.homeCache()
	started := time.Now()
	defer func() {
		// A request's panic would end only that request.
		if v := recover(); v != nil {
			work.err = fmt.Errorf("panic: %v", v)
			s.log.Error("Plex Home build panicked", "route", entry.route, "panic", v, "stack", string(debug.Stack()))
		}
		work.took = time.Since(started)
		c.mu.Lock()
		if c.builds[entry.key] == work {
			delete(c.builds, entry.key)
		}
		waiting := work.waiting
		c.mu.Unlock()
		close(work.done)
		if waiting == 0 {
			work.submitRatings()
		}
		s.log.Debug("Plex Home built", "route", entry.route, "took", work.took.Round(time.Millisecond), "waiting", waiting, "revoked", work.revoked, "changed", strings.Join(work.revokedBy, ", "), "err", errors.Join(work.err, work.b.err))
	}()
	pr := FromContext(ctx)
	if err := c.enter(ctx, work); err != nil {
		work.err = err
		return
	}
	defer c.leave(work)
	ctx, release, err := frontend.AdmitCatalogueViewer(ctx, pr.User.ID)
	if err != nil {
		work.err = err
		return
	}
	defer release()
	clock := newHomeClock(work.cancel)
	defer clock.stop()
	begun := time.Now()
	first := &homeSteps{c: c, work: work, clock: clock, started: begun, end: c.cutAt(work, begun)}
	result := s.homePass(context.WithValue(ctx, homeStepsKey{}, first), entry, rev)
	if !first.cut.Load() || result.revoked || errors.Join(result.err, result.b.err) != nil {
		work.homeResult = result
		return
	}
	if len(result.b.mc.Hub) > 0 {
		work.part = &result
		close(work.parted)
	}
	s.log.Info("Plex Home takes long, the first rows were shown", "route", entry.route, "rows", len(result.b.mc.Hub), "took", time.Since(started).Round(time.Millisecond))
	// Nothing the first rows left out may stay remembered as missing.
	whole := *pr
	whole.versionErr = nil
	ctx = context.WithValue(reqmemo.With(withRequest(ctx, &whole)), homeRefreshKey{}, true)
	ctx = context.WithValue(ctx, homeStepsKey{}, &homeSteps{c: c, work: work, clock: clock})
	homeStep(ctx) // those who got the first rows may be gone
	work.homeResult = s.homePass(ctx, entry, rev)
}

// homePass builds the screen once, and stores it if it is whole.
func (s *Server) homePass(ctx context.Context, entry homeEntry, rev frontend.HomeRevision) (work homeResult) {
	work.submitRatings = func() {}
	pr := FromContext(ctx)
	buildCtx, expiry, cacheable := s.getHost().TrackBrowseExpiry(withSectionHubGateRevision(ctx, rev))
	r := entry.tmpl.WithContext(buildCtx)
	b := s.buildHomeScreen(r, entry.build)
	steps, _ := ctx.Value(homeStepsKey{}).(*homeSteps)
	cut := steps != nil && steps.cut.Load()
	b.partial = b.partial || cut || expiry.Unread()
	work.b, work.versionErr = b, pr.versionErr
	work.unread = expiry.Unread() || b.outcome == homeFailed
	if b.err != nil {
		return
	}
	if err := ctx.Err(); err != nil {
		work.err = err
		return
	}
	// Building again after a change to a title somewhere would never end while
	// titles are written, so a viewer with limits gets this one, without the
	// titles they may not see any more.
	if entry.hard.titles != "" {
		now, _, err := s.homePageRevision(reqmemo.Detach(ctx), pr.User)
		if err == nil {
			if hard, _ := s.homeStamps(ctx, pr, now, entry.route); hard.titles != entry.hard.titles {
				// It is kept: whoever comes next has it checked again.
				err = s.dropForbiddenTitles(reqmemo.Detach(ctx), pr, b.mc, b.served)
			} else {
				err = s.dropForbiddenNames(reqmemo.Detach(ctx), pr, b.mc, b.served)
			}
		}
		if err != nil {
			work.err = err
			return
		}
	}
	entry.pluginItems, entry.until, entry.checks = b.pluginItems, expiry.Until(), expiry.Checks()
	e, err := s.prepareHomeEntry(r, b, entry)
	if err != nil {
		work.err = err
		return
	}
	s.collectHomeEntryFacts(r, b, e)
	work.e = e
	// A stored screen is compared with the viewer's stamp whenever it is served.
	// The clients that wait for this one compared theirs before it was built.
	now, _, err := s.homePageRevision(reqmemo.Detach(ctx), pr.User)
	if err == nil {
		hard, _ := s.homeStamps(ctx, pr, now, entry.route)
		if work.revoked = hard.rights != entry.hard.rights; work.revoked {
			work.revokedBy = changedHomeInputs(entry.hard, hard, false)
		}
	}
	if err != nil || work.revoked {
		work.revoked = true
		return
	}
	if cut {
		return
	}
	// Publish before the response can reach another device and before browse
	// prewarming or impression recording schedules follow-up work.
	submit := pr.versionErr == nil
	if b.skipCache || !cacheable {
		s.log.DebugContext(ctx, "Plex Home is not kept", "route", e.route, "why", "its rows could not be read, or not when they end")
	} else if submit {
		submit = s.storeHome(buildCtx, e)
		if submit && b.deferredShelf {
			s.queueHomeRefresh(e.key, e)
		}
	}
	if submit {
		work.submitRatings = sync.OnceFunc(b.submitPosterRatings)
	}
	return work
}
