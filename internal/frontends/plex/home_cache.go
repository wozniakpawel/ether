package plex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/activity"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

// Plex Home (/hubs, /hubs/promoted, /hubs/sections/{id}) is served from
// memory. A screen is built once per viewer and request shape, encoded, and
// stamped with the viewer's revision (frontend.HomeRevision: watch state,
// playlists, watchlist, favorites, exclusions, plus the policy epoch for a
// restricted viewer), the viewer's effective policy, the owner's settings
// and the Home layout. A
// request whose stamp matches is answered from the stored bytes with one
// revision read, whatever the library size. When something else changed, or it is
// old, it is shown as far as it is right now (homeEntry.use, shownNow) and built
// again behind the response, one background build at a time. So a new release is on
// the screen after the next. A change to what the viewer may see is built on the
// request, and one the viewer made is waited for. The key includes the viewer and
// the client's rendering and shelf scope so each device receives links it can open.
const (
	homeCacheMaxEntries = 256
	homeCacheMaxBytes   = 48 << 20
	// homeRefreshAfter: a screen this old is served and rebuilt behind it. One that
	// is newer is not, whatever Ether has worked out since: on a busy server that is
	// something new at every opening.
	homeRefreshAfter = time.Minute
	// homeMaxStale is how long a screen without rows is kept, and a build may last.
	homeMaxStale = 30 * time.Minute
	// homeRefreshQueue bounds pending background rebuilds; one runs at a time.
	homeRefreshQueue = 64
	// homeFailedRowRetry is how long a screen is kept without a row that could
	// not be read.
	homeFailedRowRetry = 15 * time.Second
)

type homeOutcome uint8

// Outcomes are ordered so a section failure takes precedence.
const (
	homeComplete homeOutcome = iota
	homeEmpty
	homeFailed
)

// homeBuild is one built Home screen. A failed recommendation read can
// still produce fallback rows. err is reserved for errors sent to clients.
type homeBuild struct {
	err error
	mc  *model.MediaContainer
	// served is the recommender's view of the written rows (impressions).
	served map[string]frontend.Hub
	// section is the personalization context's section (0 = Home).
	section     int
	outcome     homeOutcome
	pluginItems bool
	skipCache   bool
	// partial is set when an input was still pending (frontend.ReportHomeWorkPending).
	// The screen is stored and served until that work finishes.
	partial       bool
	awaited       bool // such an input was one of Ether's own, which will be ready soon
	deferredShelf bool

	posterRatings *posterRatingPage
}

type homeBuildFunc func(ctx context.Context, r *http.Request) homeBuild

type homeEntry struct {
	key         string
	route       string
	hard        homeStamp
	body, gz    []byte
	offset      *int
	total       *int
	size        int64
	builtAt     time.Time
	until       time.Time
	late        bool // it was over by the time the screen was done
	checks      responseexpiry.Checks
	usedAt      time.Time
	outcome     homeOutcome
	partial     bool
	generation  uint64
	pluginItems bool
	rows        []string // the names of its rows, for the log
	impressions []homeImpression
	shows       homeShows
	warm        frontend.RatingKey
	section     int
	smallHost   bool
	scope       frontend.SectionHubScope
	build       homeBuildFunc
	tmpl        *http.Request // the latest request of this shape, detached
	pr          Request
	queued      bool
	flight      *homeWork // the build behind a response
}

type homeCache struct {
	mu             sync.Mutex
	entries        map[string]*homeEntry
	closing        bool
	activity       activity.Tracker
	bytes          int64
	generation     uint64
	queue          chan string
	builds         map[string]*homeWork // for clients, by key
	building       map[*homeWork]bool   // those that have a place
	line           []*homeWork          // those that wait for one, in order
	short          map[string]shortHome // the screens that lack rows, by key
	refreshRunning bool
}

func newHomeCache() *homeCache {
	return &homeCache{
		entries:  make(map[string]*homeEntry),
		queue:    make(chan string, homeRefreshQueue),
		builds:   make(map[string]*homeWork),
		building: make(map[*homeWork]bool),
		short:    make(map[string]shortHome),
	}
}

// shortHome is since when, and when last, a screen came out with rows missing.
type shortHome struct{ since, last time.Time }

// homeShortKept is how long that is remembered.
const homeShortKept = 10 * time.Minute

// noteShort remembers whether a screen came out with rows missing, and reports
// whether they may still come in time.
func (c *homeCache) noteShort(key string, short bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !short {
		delete(c.short, key)
		return false
	}
	now := time.Now()
	for key, seen := range c.short {
		if now.Sub(seen.last) > homeShortKept {
			delete(c.short, key)
		}
	}
	seen, ok := c.short[key]
	if !ok {
		seen.since = now
	}
	seen.last = now
	if ok || len(c.short) < homeCacheMaxEntries {
		c.short[key] = seen
	}
	return now.Sub(seen.since) < homeCutAfter
}

// homeUse is how a request may use a stored screen. The apps never complete one that
// lacks rows while it is open, so they are waited for, but only once.
func (s *Server) homeUse(ctx context.Context, e *homeEntry, now homeStamp) (homeUse, string) {
	use, no := e.use(ctx, now, s.now())
	if _, limited := ctx.Deadline(); no != "" || !e.partial || !limited {
		return use, no
	}
	c := s.homeCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if seen, ok := c.short[e.key]; ok && time.Since(seen.since) < homeCutAfter {
		use.asIs, use.wait = false, max(use.wait, homeCutAfter)
	}
	return use, no
}

// serveHome answers a Home route from the viewer's cached screen, or builds,
// writes and stores it.
func (s *Server) serveHome(w http.ResponseWriter, r *http.Request, route string, build homeBuildFunc) {
	manage, _ := r.Context().Value(manageSectionHubsKey{}).(bool)
	if r.Method == http.MethodGet && !manage {
		s.refreshLiveFavorites(r)
	}
	ctx := r.Context()
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	ctx = context.WithValue(ctx, pluginHomeDeadlineKey{}, time.Now().Add(pluginShelfHomeWait))
	r = r.WithContext(ctx)
	pr := FromContext(ctx)
	w.Header().Add("Vary", "X-Plex-Language, X-Plex-Accept-Language, Accept-Language")
	head := r.Method == http.MethodHead
	uncached := func() {
		if head {
			s.writeHomeHead(w, r)
			return
		}
		s.writeHomeBuild(w, r, s.buildHomeScreen(r, build))
	}
	if s.homeCache() == nil || pr == nil || pr.User == nil {
		uncached()
		return
	}
	section := isSectionHome(route)
	if section {
		traceSectionHubPhase(ctx, "section_hubs_revision")
	}
	rev, ok, err := s.homePageRevision(ctx, pr.User)
	if err != nil {
		if section {
			perftrace.CataloguePhase(ctx, "section_hubs_revision_failed")
		}
		s.writeErr(w, r, err)
		return
	}
	if !ok {
		uncached()
		return
	}
	if section {
		traceSectionHubPhase(ctx, "section_hubs_cache_validation")
	}
	key := s.homeKey(route, r, pr)
	hard := s.homeResponseStamps(ctx, pr, rev, route)
	c := s.homeCache()
	c.mu.Lock()
	e := c.entries[key]
	c.mu.Unlock()
	shape := homeShape{key: key, route: route, build: build, last: e}
	if e != nil {
		use, no := s.homeUse(ctx, e, hard)
		if no == "" {
			c.mu.Lock()
			if e.usedAt = time.Now(); !head {
				e.tmpl, e.pr = detachedTemplate(r, pr)
				e.smallHost = frontend.SmallHostHomeRead(ctx)
			}
			c.mu.Unlock()
		}
		var shown *homeEntry
		switch {
		case no != "" || use.wait > 0:
		case use.asIs:
			shown = e
		case !head:
			shape.checked = s.checkHome(r, e, hard)
			late := time.NewTimer(homeCheckPatience)
			defer late.Stop()
			select {
			case shown = <-shape.checked:
				if shown == nil {
					shape.last, no = nil, "nothing of it is left"
				}
			case <-late.C:
				no = "the check takes long"
			case <-ctx.Done():
				return
			}
		}
		switch {
		case shown != nil && head:
			s.writeBody(w, r, http.StatusOK, e.body, e.gz, e.offset, e.total)
			return
		case shown != nil:
			if use.renew {
				s.queueHomeRefresh(key, e)
			}
			perftrace.CacheHit(ctx)
			s.writeStoredHome(w, r, shown)
			return
		case !head:
			s.logHomeRebuild(ctx, route, e, hard, no)
		}
	}
	if head {
		s.writeHomeHead(w, r)
		return
	}
	s.serveHomeBuild(w, r, shape, rev, hard)
}

// writeHomePartialHeaders tells the client not to keep a screen that lacks
// rows still being prepared.
func writeHomePartialHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Ether-Home-Partial", "1")
	w.Header().Set("Cache-Control", "no-store")
}

// prepareHomeEntry encodes and stamps a screen for either publication path.
func (s *Server) prepareHomeEntry(r *http.Request, b homeBuild, e homeEntry) (*homeEntry, error) {
	body, err := s.encodeResponse(r, b.mc)
	if err != nil {
		return nil, err
	}
	e.body, e.gz = body, gzipBody(body)
	e.offset, e.total = b.mc.Offset, b.mc.TotalSize
	e.builtAt = time.Now()
	e.usedAt = e.builtAt
	e.late = !responseexpiry.Valid(e.until, s.now())
	for _, row := range b.mc.Hub {
		e.rows = append(e.rows, row.HubIdentifier)
	}
	e.outcome, e.pluginItems, e.section, e.partial = b.outcome, b.pluginItems, b.section, b.partial
	if e.outcome == homeComplete && len(b.mc.Hub) == 0 {
		e.outcome = homeEmpty
	}
	return &e, nil
}

func (s *Server) collectHomeEntryFacts(r *http.Request, b homeBuild, e *homeEntry) {
	e.impressions = s.impressionHubs(FromContext(r.Context()), b.mc.Hub, b.served)
	e.shows = s.collectHomeShows(reqmemo.Detach(r.Context()), FromContext(r.Context()).User, b.mc, b.served, e.hard.titles != "")
	e.warm, _ = firstBrowseWarmKey(b.mc.Hub)
}

// A HEAD probe can send representation headers without producing the
// representation. Content-Length and paging headers require a built screen.
func (s *Server) writeHomeHead(w http.ResponseWriter, r *http.Request) {
	pr := FromContext(r.Context())
	if pr.versionErr != nil {
		writeHTTPError(w, http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	h.Set("Content-Type", pr.Format.ContentType())
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "no-cache")
	}
	w.WriteHeader(http.StatusOK)
}

// homePageRevision is what a stored screen is compared with.
func (s *Server) homePageRevision(ctx context.Context, viewer *frontend.User) (frontend.HomeRevision, bool, error) {
	return s.homeRevision(frontend.WithoutHomeRowsRevision(ctx), viewer)
}

func (s *Server) homeRevision(ctx context.Context, viewer *frontend.User) (frontend.HomeRevision, bool, error) {
	if viewer == nil {
		return s.exp().HomeRevision(ctx, nil)
	}
	library := frontend.SectionHubScopeFrom(ctx).Library
	omitAvailability, omitRows := frontend.OmitHomeAvailabilityRevision(ctx), frontend.OmitHomeRowsRevision(ctx)

	type snapshot struct {
		revision  frontend.HomeRevision
		supported bool
	}
	value, err := reqmemo.Do(ctx, fmt.Sprintf("plex:home-revision:%p:%d:%d:%t:%t", s, viewer.ID, library, omitAvailability, omitRows), func() (snapshot, error) {
		revision, supported, err := s.exp().HomeRevision(ctx, viewer)
		return snapshot{revision, supported}, err
	})
	return value.revision, value.supported, err
}

type homePluginReadKey struct{}
type homeShelfDeferredKey struct{}

func buildingHomeScreen(ctx context.Context) bool {
	_, ok := ctx.Value(homePluginReadKey{}).(*atomic.Bool)
	return ok
}

type homeRefreshKey struct{}

// clientHomeBuild reports a Home screen built while a client waits. A
// background refresh keeps serving the stored screen, so it can wait for
// slow inputs instead of storing a partial one over it.
func clientHomeBuild(ctx context.Context) bool {
	return buildingHomeScreen(ctx) && ctx.Value(homeRefreshKey{}) == nil
}

// A plugin sync invalidates screens whose contents came from plugin items.
func markHomePluginRead(ctx context.Context) {
	if read, ok := ctx.Value(homePluginReadKey{}).(*atomic.Bool); ok {
		read.Store(true)
	}
}

func (s *Server) logHomePending(ctx context.Context, section int) {
	if !s.log.Enabled(ctx, slog.LevelDebug) {
		return
	}
	var trace [8]uintptr
	n := runtime.Callers(3, trace[:])
	if n == 0 {
		return
	}
	frames := runtime.CallersFrames(trace[:n])
	for {
		frame, more := frames.Next()
		if !strings.HasSuffix(frame.Function, ".ReportHomeWorkPending") && !strings.HasSuffix(frame.Function, ".ReportHomeWorkLater") && !strings.HasSuffix(frame.Function, ".reportRecommendationPending") {
			s.log.DebugContext(ctx, "Plex Home row is pending", "section", section, "source", frame.Function, "line", frame.Line)
			return
		}
		if !more {
			return
		}
	}
}

func (s *Server) buildHomeScreen(r *http.Request, build homeBuildFunc) homeBuild {
	var read, deferred atomic.Bool
	var work frontend.HomeWork
	ctx := frontend.WithPublishedCollectionReads(frontend.WithPublishedAvailability(s.exp().NoProviderWait(r.Context())))
	ctx = frontend.WithHomeSourceReporter(ctx, s.getHost().ReportHomeSourceFailure)
	ctx = context.WithValue(ctx, homePluginReadKey{}, &read)
	ctx = context.WithValue(ctx, homeShelfDeferredKey{}, &deferred)
	observed := work.Observe(reqmemo.WithPageSnapshot(ctx))
	ctx = frontend.WithFullHomeWorkPending(observed, func() {
		frontend.ReportHomeWorkPending(observed)
		s.logHomePending(r.Context(), 0)
	})
	ctx, posterRatings := s.withPosterRatingPage(ctx)
	b := build(ctx, r.WithContext(ctx))
	if b.awaited = work.Awaited(); work.Pending() {
		// Stored like any screen, under a check that holds until pending
		// work finishes (responseexpiry, core.HomeWorkSettled). Rebuilding
		// before then would read the same unfinished inputs again.
		b.partial = true
		responseexpiry.From(ctx).MarkPartial()
	}
	b.deferredShelf = deferred.Load()
	if b.deferredShelf {
		b.partial = true
		responseexpiry.Note(ctx, s.now().Add(pluginShelfLandingTTL))
	}
	b.pluginItems = read.Load()
	if b.err != nil {
		return b
	}
	b.posterRatings = posterRatings
	for _, h := range b.mc.Hub {
		for _, item := range h.Metadata {
			if key, err := frontend.ParseRatingKey(item.RatingKey); err == nil && key.IsPluginKey() {
				b.pluginItems = true
			}
		}
	}
	return b
}

func (b homeBuild) submitPosterRatings() {
	if b.posterRatings == nil || len(b.posterRatings.candidates) == 0 {
		return
	}
	for _, h := range b.mc.Hub {
		b.posterRatings.submit(h.Metadata)
	}
}

// writeHomeBuild writes an uncached build exactly as the handler always did.
func (s *Server) writeHomeBuild(w http.ResponseWriter, r *http.Request, b homeBuild) {
	if b.err != nil {
		writePluginShelfError(w, b.err)
		return
	}
	if b.short() {
		writeHomePartialHeaders(w)
	}
	pr := FromContext(r.Context())
	if s.writeStatus(w, r, http.StatusOK, b.mc) {
		b.submitPosterRatings()
	}
	if pr.versionErr == nil {
		s.recordCompactImpressions(pr, s.hubContext(pr, b.section), s.impressionHubs(pr, b.mc.Hub, b.served))
	}
	s.warmBrowseLink(r.Context(), pr, b.mc.Hub)
}

// homePlaybackMedia stamps only the session facts that can affect row media
// rendering. Timeline position is independent of the advertised media.
func (s *Server) homePlaybackMedia(pr *Request) string {
	if s.playback() == nil || pr.ClientID == "" {
		return ""
	}
	var media []string
	for _, ps := range s.playback().Sessions() {
		if ps != nil && ps.UserID == pr.User.ID && ps.ClientID == pr.ClientID {
			var release, version string
			if ps.Resolution != nil {
				release, version = ps.Resolution.Release.ID, ps.Resolution.VersionSelector
			}
			wire, _ := json.Marshal([]any{ps.ID, ps.Key, release, version, ps.Info})
			digest := sha256.Sum256(wire)
			media = append(media, hex.EncodeToString(digest[:]))
		}
	}
	slices.Sort(media)
	return strings.Join(media, ",")
}

// homeKey includes the request scope used by shelf generation links,
// along with the route, query, paging, format and effective client profile.
func (s *Server) homeKey(route string, r *http.Request, pr *Request) string {
	q := url.Values{}
	for k, vs := range r.URL.Query() {
		switch strings.ToLower(k) {
		case "x-plex-token", "x-plex-client-identifier", "x-plex-session-identifier", "x-plex-device-name",
			"x-plex-device-screen-resolution", "x-plex-device-pixel-ratio", "devicepixelratio":
			continue
		}
		// selectHomeHubs treats identifiers as a set. Preserve value order
		// for other options, including those read with Values.Get.
		if k == "identifier" {
			vs = append([]string(nil), vs...)
			sort.Strings(vs)
		}
		q[k] = vs
	}
	caps := s.clientCaps(pr)
	caps.ClientID, caps.DeviceName = "", ""
	capsJSON, _ := json.Marshal(caps)
	h := sha256.New()
	for _, part := range []string{route, strconv.FormatInt(pr.User.ID, 10), q.Encode(), strconv.Itoa(int(pr.Format)),
		strconv.Itoa(pr.Start), strconv.Itoa(pr.Size), strconv.FormatBool(pr.HasPage), strconv.FormatBool(pr.Remote),
		pr.Product, pr.Version, pr.Platform, pr.PlatformVersion, pr.Device, pr.Model,
		pr.Language, pr.ProfileExtra, pr.ClientCapabilities, string(capsJSON), strconv.FormatBool(pr.hideUnwatchedEpisodeCounts)} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	if pr.RowLocale != "" && pr.RowLocale != "en" {
		h.Write([]byte(pr.RowLocale))
	}
	return hex.EncodeToString(h.Sum(nil))
}

type recommendationRevisionSource interface {
	RecommendationRevision(viewerID int64) uint64
}

const sectionHomePrefix = "hubs/sections/"

func isSectionHome(route string) bool { return strings.HasPrefix(route, sectionHomePrefix) }

func (s *Server) homeRecommendationRevision(viewerID int64) uint64 {
	if revision := s.getHost().RecommendationRevision; revision != nil {
		return revision(viewerID)
	}
	if source, ok := s.recommender().(recommendationRevisionSource); ok {
		return source.RecommendationRevision(viewerID)
	}
	return 0
}

type homeStamp struct {
	authorization    string
	rights           string // the part of it that says what the viewer may or wants to see
	titles           string // for a viewer with limits: moves with every change to a title anywhere
	recommendations  uint64
	sectionCatalogue uint64
	kindSync         uint64
}

func (s homeStamp) matches(other homeStamp, pluginItems bool) bool {
	return s.authorization == other.authorization && s.recommendations == other.recommendations && s.sectionCatalogue == other.sectionCatalogue && (!pluginItems || s.kindSync == other.kindSync)
}

// homeStamps returns the hard stamp (a mismatch rebuilds on the request)
// and the soft one (a mismatch refreshes behind the response).
func (s *Server) homeStamps(ctx context.Context, pr *Request, rev frontend.HomeRevision, route string) (homeStamp, string) {
	restricted := s.viewerRestricted(pr.User)
	viewerJSON := *pr.User
	viewerJSON.Thumb = "" // Home doesn't show it
	userJSON, _ := json.Marshal(viewerJSON)
	var layout, rows, config, catalog, libs, contents, kindSync, availability, pins, grants, accounts, safety, episodeOrder uint64
	if fn := s.getHost().PageFreshness; fn != nil {
		f := fn()
		layout, config, catalog, libs, contents, kindSync, availability = f.Layout, f.Config, f.Catalog, f.LibraryRights, f.Libraries, f.KindSync, f.Availability
		// Somebody saved the layout. The rows of collections on it are read again
		// every few minutes, and nobody looks for what is new on them.
		rows = layout
		if f.LayoutSettings != 0 {
			layout = f.LayoutSettings
		}
		pins, grants, accounts, safety = f.PlaybackPins, f.Grants, f.AccountAccess, f.Safety
		episodeOrder = f.EpisodeOrder
	}
	section := isSectionHome(route)
	viewer := rev.MembershipStamp()
	var gateHard, withdrawn, own string
	soft := strconv.FormatUint(catalog, 36)
	if rev.ScopedSectionHubs {
		scope := frontend.SectionHubScopeFrom(ctx)
		selected := []frontend.SectionHubRevision{rev.MovieHubs, rev.ShowHubs}
		gateHard = fmt.Sprintf("|%q|%d", rev.SectionGatePolicy, rev.SectionGateFallback)
		if section {
			switch scope.Media {
			case frontend.TypeMovie:
				selected = selected[:1]
			case frontend.TypeShow:
				selected = selected[1:]
			}
			restricted = restricted || rev.SectionUsesRules
			if rev.SectionViewer != "" {
				viewer = rev.SectionViewer
			}
			availability = rev.SectionGateFallback
			withdrawn = fmt.Sprint(rev.SectionMembershipLoss)
			own = homeStampPart("play versions", pins) + homeStampPart("collection", rev.SectionCollectionHash)
			soft = strconv.FormatInt(rev.SectionMembership, 10)
		}
		for _, revisions := range selected {
			gateHard += fmt.Sprintf("|%d", revisions.Visibility)
			withdrawn += fmt.Sprintf("|%d", revisions.Revocations)
			soft += fmt.Sprintf("|%d|%d", revisions.Generation, revisions.Admissions)
		}
	}
	hard := homeStampPart("viewer", viewer) + homeStampPart("availability", availability) + homeStampPart("layout", layout) + homeStampPart("collection rows", rows) +
		homeStampPart("settings", config) + homeStampPart("libraries", libs) + homeStampPart("library contents", contents) + homeStampPart("restricted", restricted) +
		homeStampPart("delegated", pr.User.Delegated) + homeStampPart("account", string(userJSON)) + homeStampPart("sections", gateHard) + homeStampPart("withdrawn", withdrawn) + own +
		homeStampPart("grants", grants) + homeStampPart("accounts", accounts) + homeStampPart("safety", safety) + homeStampPart("episode order", episodeOrder)
	rights := fmt.Sprintf("%t|%t|%s|%q|%q|%q|%d|%d|%d|%d|%d", restricted, pr.User.Delegated, userJSON, rev.ViewerVisibility, rev.ViewerHidden,
		rev.SectionGatePolicy, grants, accounts, safety, libs, config)
	var titles string
	if strict := s.getHost().StrictViewer; restricted || strict != nil && strict(pr.User) {
		// A title that changed anywhere may be one they must no longer see, and
		// one that left a library may have been in no other they may see.
		titles = strconv.FormatInt(rev.Policy, 36) + "|" + gateHard + "|" + withdrawn + "|" + strconv.FormatUint(contents, 36)
	}
	if !section {
		// Changes to the evidence behind Newly Available rows need a new
		// response even when ordinary activity can refresh behind the screen.
		hard += homeStampPart("new release rows", rev.AvailabilityRows) + homeStampPart("ranking", rev.Ranking)
	}
	if restricted {
		hard += homeStampPart("policy", rev.Policy)
	} else if !section || !rev.ScopedSectionHubs {
		soft += "|" + strconv.FormatInt(rev.Policy, 36)
	}
	if live, ok := s.svc().liveTV.(frontend.LiveHomeShelves); ok && s.liveTVEnabled() {
		soft += "|" + live.LiveHomeRevision(ctx, pr.User)
	}
	if route == continueHomeRoute {
		// Its cards say how far the viewer has got, also in what they had begun before.
		hard += homeStampPart("playhead", rev.Viewer)
	}
	hard += homeStampPart("rights", rights) + homeStampPart("titles", titles)
	hc := s.hubContext(pr, 0)
	soft += "|" + hc.Daypart + "|" + strconv.FormatBool(hc.Weekend) + "|" + hc.Now.Format("2006-01-02T15")
	recommendations := rev.Recommendations
	if recommendations == 0 {
		recommendations = s.homeRecommendationRevision(pr.User.ID)
	}
	stamp := homeStamp{authorization: hard, rights: rights, titles: titles, kindSync: kindSync, recommendations: recommendations}
	if section && !rev.ScopedSectionHubs {
		stamp.sectionCatalogue = catalog
	}
	return stamp, soft
}

func (s *Server) homeResponseStamps(ctx context.Context, pr *Request, rev frontend.HomeRevision, route string) homeStamp {
	hard, _ := s.homeStamps(ctx, pr, rev, route)
	hard.authorization += homeStampPart("playing", s.homePlaybackMedia(pr))
	return hard
}

func withSectionHubGateRevision(ctx context.Context, rev frontend.HomeRevision) context.Context {
	if !rev.ScopedSectionHubs {
		return ctx
	}
	scope := frontend.SectionHubScopeFrom(ctx)
	scope.SharedGate = rev.SharedSectionGate
	movies, shows := rev.MovieHubs, rev.ShowHubs
	if scope.SharedGate {
		switch scope.Media {
		case frontend.TypeMovie:
			shows = frontend.SectionHubRevision{}
		case frontend.TypeShow:
			movies = frontend.SectionHubRevision{}
		}
	}
	scope.GateRevision = fmt.Sprintf("%s/%d/%d/%d/%d/%d",
		rev.SectionGatePolicy, rev.SectionGateFallback, movies.Admissions, movies.Revocations,
		shows.Admissions, shows.Revocations)
	return frontend.WithSectionHubScope(ctx, scope)
}

// detachedTemplate keeps what a background rebuild needs from a request:
// its URL and headers, without its body or context.
func detachedTemplate(r *http.Request, pr *Request) (*http.Request, Request) {
	t := &http.Request{Method: http.MethodGet, URL: r.URL, Header: r.Header.Clone(), Host: r.Host, RemoteAddr: r.RemoteAddr, Proto: r.Proto, ProtoMajor: r.ProtoMajor, ProtoMinor: r.ProtoMinor}
	return t, *pr
}

// storeHome keeps a screen, and reports whether it did. One that is out of date by
// the time it is done is kept too: that is so of every one on a busy server.
func (s *Server) storeHome(ctx context.Context, e *homeEntry) bool {
	c := s.homeCache()
	c.mu.Lock()
	last := c.entries[e.key]
	c.mu.Unlock()
	behind := e.flight != nil
	no := s.keepHome(ctx, e) // others may change it from now on
	if s.log.Enabled(ctx, slog.LevelDebug) {
		args := []any{"route", e.route, "rows", len(e.rows), "bytes", len(e.body), "unfinished", e.partial, "behind", behind}
		if last != nil {
			args = append(args, "rows_before", len(last.rows), "gone", strings.Join(slices.DeleteFunc(slices.Clone(last.rows), func(id string) bool { return slices.Contains(e.rows, id) }), ", "))
		}
		if no != "" {
			s.log.DebugContext(ctx, "Plex Home is not kept", append(args, "why", no)...)
		} else {
			s.log.DebugContext(ctx, "Plex Home is kept", args...)
		}
	}
	return no == ""
}

func (s *Server) keepHome(ctx context.Context, e *homeEntry) (no string) {
	switch {
	case e.outcome == homeFailed:
		return "failed"
	case e.partial && e.outcome == homeEmpty:
		return "unfinished and empty"
	case e.until.Equal(responseexpiry.Never):
		return "a row could not be read"
	case !onlyChecks(e.checks.Failed(ctx), availabilityChecks...):
		return "check"
	}
	e.size = int64(len(e.body)+len(e.gz)) + 2048 + e.shows.size()
	for _, r := range e.impressions {
		e.size += int64(len(r.id)+len(r.title)) + 8*int64(len(r.keys)) + 64
	}
	c := s.homeCache()
	// An unfinished screen never takes the place of a whole one that can still
	// be shown.
	var whole *homeEntry
	if e.partial {
		c.mu.Lock()
		whole = c.entries[e.key]
		c.mu.Unlock()
		if whole != nil {
			use, no := whole.use(ctx, e.hard, s.now())
			if no != "" || use.wait > homeBriefPatience || whole.partial || whole.outcome != homeComplete || time.Since(whole.builtAt) > homeUnchecked {
				whole = nil
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return "it took too long"
	}
	if e.size > homeCacheMaxBytes/8 {
		return "too large"
	}
	old := c.entries[e.key]
	if e.flight != nil {
		// A refresh may only publish while its entry still owns the flight.
		if old == nil || old.flight != e.flight {
			return "another one is newer"
		}
		e.usedAt, e.tmpl, e.pr, e.smallHost = old.usedAt, old.tmpl, old.pr, old.smallHost
	}
	if old != nil {
		// Compare build starts so a slow build cannot undo a newer publication.
		if old.generation > e.generation || old.hard.recommendations > e.hard.recommendations {
			return "another one is newer"
		}
		if e.partial && old == whole {
			return "unfinished, and there is a whole one"
		}
		c.bytes -= old.size
		if e.flight != nil || old.hard.matches(e.hard, old.pluginItems) {
			e.queued, e.flight = old.queued, old.flight
		}
		delete(c.entries, e.key)
	}
	for len(c.entries) >= homeCacheMaxEntries || c.bytes+e.size > homeCacheMaxBytes {
		var victim *homeEntry
		for _, o := range c.entries {
			if victim == nil || o.usedAt.Before(victim.usedAt) {
				victim = o
			}
		}
		if victim == nil {
			// Retain the entry owning the flight even under cache pressure.
			break
		}
		c.bytes -= victim.size
		delete(c.entries, victim.key)
	}
	c.entries[e.key] = e
	c.bytes += e.size
	return ""
}

func (s *Server) queueHomeRefresh(key string, expected *homeEntry) {
	c := s.homeCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	if c.closing || e != expected || e.queued || e.flight != nil || len(c.queue) == cap(c.queue) {
		return
	}
	e.queued = true
	c.activity.Add()
	c.queue <- key
	if !c.refreshRunning {
		c.refreshRunning = true
		s.wg.Add(1)
		go s.homeRefresher(c)
	}
}

func (s *Server) homeRefresher(c *homeCache) {
	defer s.wg.Done()
	for {
		c.mu.Lock()
		if len(c.queue) == 0 {
			c.refreshRunning = false
			c.mu.Unlock()
			return
		}
		key := <-c.queue
		closing := c.closing
		c.mu.Unlock()
		if !closing {
			s.refreshHome(key)
		}
		c.activity.Done()
	}
}

func (s *Server) refreshHome(key string) {
	c := s.homeCache()
	c.mu.Lock()
	e := c.entries[key]
	if e != nil {
		e.queued = false // whatever comes of it, the next one may be queued
	}
	if c.closing || e == nil || e.flight != nil {
		c.mu.Unlock()
		return
	}
	// Claim the flight before reading revisions so a concurrent request
	// cannot schedule another rebuild while this one samples its inputs.
	flight := &homeWork{viewer: e.pr.User.ID, small: e.route == continueHomeRoute, until: time.Now()}
	e.flight = flight
	c.generation++
	entry := homeEntry{key: key, route: e.route, generation: c.generation, scope: e.scope, build: e.build, flight: flight, tmpl: e.tmpl, pr: e.pr, smallHost: e.smallHost}
	prc := e.pr
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if cur := c.entries[key]; cur != nil && cur.flight == flight {
			cur.flight = nil
		}
		c.mu.Unlock()
	}()
	ctx, cancel := context.WithCancel(context.WithValue(s.ctx, homeRefreshKey{}, true))
	defer cancel()
	ctx = s.storedHomeContext(ctx, &entry, &prc)
	// It gives its place back to people between two rows.
	if c.enter(ctx, flight) != nil {
		return
	}
	defer c.leave(flight)
	clock := newHomeClock(cancel)
	defer clock.stop()
	ctx = context.WithValue(ctx, homeStepsKey{}, &homeSteps{c: c, work: flight, clock: clock})
	pr := FromContext(ctx)
	rev, ok, err := s.homePageRevision(ctx, pr.User)
	if !ok || err != nil {
		return
	}
	entry.hard = s.homeResponseStamps(ctx, pr, rev, entry.route)
	s.homePass(ctx, entry, rev).submitRatings()
}

// storedHomeContext is ctx as a request for this screen by pr has it.
func (s *Server) storedHomeContext(ctx context.Context, e *homeEntry, pr *Request) context.Context {
	pr.wideCardOverlays = s.wideCardOverlaysAvailable()
	ctx = frontend.WithSectionHubScope(withRequest(ctx, pr), e.scope)
	if s.plexMetaOn() {
		ctx = frontend.WithPlexSaferRating(ctx)
	}
	if e.smallHost {
		ctx = frontend.WithSmallHostHomeRead(ctx)
	}
	return reqmemo.With(ctx)
}

// homeAhead begins the build of an app's Home when that is older than homeUnchecked,
// and the app has asked its first question. It asks for Home soon after, and joins
// the build. A page is young again then, so an app that keeps asking in the
// background has one built every six hours at most.
func (s *Server) homeAhead(pr *Request) {
	c := s.homeCache()
	if c == nil || pr == nil || pr.User == nil || pr.ClientID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return
	}
	// Continue Watching is a question of its own.
	last := map[bool]*homeEntry{}
	for _, e := range c.entries {
		if e.pr.User.ID != pr.User.ID || e.pr.ClientID != pr.ClientID || isSectionHome(e.route) {
			continue
		}
		if small := e.route == continueHomeRoute; last[small] == nil || e.usedAt.After(last[small].usedAt) {
			last[small] = e
		}
	}
	for _, e := range last {
		if time.Since(e.builtAt) <= homeUnchecked || c.builds[e.key] != nil {
			continue
		}
		shape := homeShape{key: e.key, route: e.route, build: e.build}
		tmpl, asked := e.tmpl, e.pr
		asked.User, asked.versionErr = pr.User, nil
		entry := homeEntry{scope: e.scope, smallHost: e.smallHost}
		s.wg.Go(func() {
			ctx := s.storedHomeContext(s.ctx, &entry, &asked)
			rev, ok, err := s.homePageRevision(ctx, asked.User)
			if !ok || err != nil {
				return
			}
			if work := s.homeWork(tmpl.WithContext(ctx), shape, rev, s.homeResponseStamps(ctx, &asked, rev, shape.route)); work != nil {
				s.leaveHomeWork(work)
			}
		})
	}
}

// gzipBody precompresses a stored body the way writeBody would.
func gzipBody(body []byte) []byte {
	if len(body) <= 1024 {
		return nil
	}
	var buf bytes.Buffer
	_ = writeGzip(&buf, body)
	return buf.Bytes()
}

// homeImpression is one written row reported to the recommender: the
// row's identity and its item keys (the recommender reads nothing else).
type homeImpression struct {
	id, title string
	keys      []frontend.RatingKey
}

// impressionHubs uses the rendered membership. The paint already applied
// visibility and paging, so recording needs neither policy nor catalogue reads.
func (s *Server) impressionHubs(pr *Request, written []model.Hub, served map[string]frontend.Hub) []homeImpression {
	if _, ok := s.recommender().(frontend.ImpressionSink); !ok || pr.User == nil {
		return nil
	}
	out := make([]homeImpression, 0, len(written))
	for _, rendered := range written {
		hub, ok := served[rendered.HubIdentifier]
		if !ok {
			continue
		}
		keys := make([]frontend.RatingKey, 0, len(rendered.Metadata))
		for _, item := range rendered.Metadata {
			if key, err := frontend.ParseRatingKey(item.RatingKey); err == nil {
				keys = append(keys, key)
			}
		}
		out = append(out, homeImpression{id: hub.ID, title: hub.Title, keys: keys})
	}
	return out
}

func (s *Server) recordCompactImpressions(pr *Request, hc frontend.HubContext, rows []homeImpression) {
	sink, ok := s.recommender().(frontend.ImpressionSink)
	if !ok || pr.User == nil || len(rows) == 0 {
		return
	}
	hubs := make([]frontend.Hub, len(rows))
	for i, r := range rows {
		items := make([]frontend.Title, len(r.keys))
		for j, k := range r.keys {
			items[j].Key = k
		}
		hubs[i] = frontend.Hub{ID: r.id, Title: r.title, Items: items}
	}
	if home, ok := sink.(frontend.HomeImpressionSink); ok {
		home.RecordHomeImpressions(pr.User, hc, hubs)
		return
	}
	sink.RecordImpressions(pr.User, hc, hubs)
}

func (s *Server) warmKey(ctx context.Context, pr *Request, key frontend.RatingKey) {
	if key == 0 || pr == nil || pr.User == nil || libraryToolClient(pr) {
		return
	}
	if pw, ok := s.playback().(frontend.Prewarmer); ok {
		pw.Prewarm(frontend.DetachQueryStats(context.WithoutCancel(ctx)), pr.User, key, s.clientCaps(pr), frontend.PrewarmOptions{Reason: frontend.PrewarmBrowse})
	}
}

// BackgroundBusy counts Home screens and guide work that are queued or
// still being built behind a response.
func (s *Server) BackgroundBusy() int {
	n := 0
	s.liveGuideDay.mu.Lock()
	if s.liveGuideDay.building {
		n++
	}
	s.liveGuideDay.mu.Unlock()
	c := s.homeCache()
	if c == nil {
		return n
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	n += len(c.queue)
	for _, work := range c.builds {
		if work.waiting == 0 {
			n++
		}
	}
	for _, e := range c.entries {
		if e.queued || e.flight != nil {
			n++
		}
	}
	return n
}

func (s *Server) backgroundSignals() []<-chan struct{} {
	var guide <-chan struct{}
	s.liveGuideDay.mu.Lock()
	if s.liveGuideDay.building {
		guide = s.liveGuideDay.ready
	}
	s.liveGuideDay.mu.Unlock()
	// A detached shelf may publish rows and queue another Home build.
	shelf := s.pluginShelfWork.Idle()
	if c := s.homeCache(); c != nil {
		return []<-chan struct{}{guide, shelf, c.activity.Idle()}
	}
	return []<-chan struct{}{guide, shelf}
}
