package resolver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// The release console is the owner's view into release selection: an
// interactive search that explains every result with the same ranking
// Resolve uses, owner pins (pins.go), the blocklist (blocklist.go) and the
// persisted resolution history (history.go).
//
// All SQL here is written to run unchanged on PostgreSQL as well as SQLite.
func init() {
	store.Register("resolver", 3, `
ALTER TABLE resolver_bad ADD COLUMN name TEXT NOT NULL DEFAULT '';
ALTER TABLE resolver_bad ADD COLUMN indexer TEXT NOT NULL DEFAULT '';
ALTER TABLE resolver_bad ADD COLUMN rating_key INTEGER NOT NULL DEFAULT 0;
ALTER TABLE resolver_bad ADD COLUMN title_name TEXT NOT NULL DEFAULT '';
ALTER TABLE resolver_bad ADD COLUMN source TEXT NOT NULL DEFAULT 'auto';
ALTER TABLE resolver_bad ADD COLUMN manual INTEGER NOT NULL DEFAULT 0;
ALTER TABLE resolver_bad ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0;
UPDATE resolver_bad SET updated_at = created_at;
CREATE INDEX resolver_bad_updated ON resolver_bad(updated_at);
CREATE INDEX resolver_bad_title ON resolver_bad(rating_key);
CREATE TABLE resolver_pins (
  rating_key INTEGER PRIMARY KEY,
  release_id TEXT NOT NULL,
  release_json TEXT NOT NULL,
  title_name TEXT NOT NULL DEFAULT '',
  note TEXT NOT NULL DEFAULT '',
  pinned_at INTEGER NOT NULL,
  last_status TEXT NOT NULL DEFAULT '',
  last_reason TEXT NOT NULL DEFAULT '',
  last_checked_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE resolver_history (
  id INTEGER PRIMARY KEY,
  resolved_at INTEGER NOT NULL,
  rating_key INTEGER NOT NULL,
  title_name TEXT NOT NULL DEFAULT '',
  profile TEXT NOT NULL DEFAULT '',
  release_id TEXT NOT NULL DEFAULT '',
  release_name TEXT NOT NULL DEFAULT '',
  indexer TEXT NOT NULL DEFAULT '',
  size INTEGER NOT NULL DEFAULT 0,
  error TEXT NOT NULL DEFAULT '',
  failover INTEGER NOT NULL DEFAULT 0,
  pinned INTEGER NOT NULL DEFAULT 0,
  candidates INTEGER NOT NULL DEFAULT 0,
  trace TEXT NOT NULL DEFAULT ''
);
CREATE INDEX resolver_history_at ON resolver_history(resolved_at);
CREATE INDEX resolver_history_title ON resolver_history(rating_key, resolved_at);`)
}

const (
	maxRememberedReleases = 4096
	maxSeasonPinReleases  = 32768
	maxHealthResults      = 1024
	defaultHistoryMax     = 5000
	defaultHistoryMaxAge  = 90 * 24 * time.Hour
	maxTraceCandidates    = 50
)

// Console errors the owner API maps to client errors.
var (
	ErrUnknownRelease = errors.New("release is not among recent search results; search again")
	ErrUnknownProfile = errors.New("no such quality profile")
	ErrNotPinnable    = errors.New("only movies and episodes can be pinned")
)

// Special console profile names.
const (
	// ProfileNone lists results without profile gates: identity, client
	// and blocklist rules still apply, quality policy does not.
	ProfileNone = "none"
	// ProfileDownload is the owner's default profile reshaped for an
	// offline download, as SelectProfile does for caps.Download.
	ProfileDownload = "download"
)

type seasonPinChoice struct {
	key core.RatingKey
	id  string
}

type rememberedRelease struct {
	rel       core.Release
	titleKey  core.RatingKey
	titleName string
}

// consoleState holds the console's in-memory state. Pins are mirrored
// from the database; remembered releases fill blocklist metadata and let
// the owner act on a search result by id.
type consoleState struct {
	pinActions sync.Mutex // serializes conflicting owner pin and block actions
	mu         sync.Mutex
	pins       map[core.RatingKey]Pin
	// pinsByRelease lists the titles pinned to each release. It changes
	// with pins, under mu, through setPinLocked and deletePinLocked.
	pinsByRelease map[string][]core.RatingKey
	// pinWrites counts this node's writes to pins, under mu. A reload
	// whose read began before one of them is discarded (pinReadStale).
	pinWrites     uint64
	viewerChoices map[viewerChoiceKey]ViewerChoice
	recent        map[string]rememberedRelease
	order         []string
	seasonPins    *lru.Cache[string, map[seasonPinChoice]core.Release]
	discOffers    *lru.Cache[core.RatingKey, []core.Release]
	checks        map[string]HealthResult
	blocks        map[string]BlockEntry // memory-only mode (no database)
	history       []HistoryRecord       // memory-only mode (no database)
	historySeq    int64
	historyMax    int
	historyAge    time.Duration
}

func (c *consoleState) init(opts Options) {
	c.pins = map[core.RatingKey]Pin{}
	c.pinsByRelease = map[string][]core.RatingKey{}
	c.viewerChoices = map[viewerChoiceKey]ViewerChoice{}
	c.recent = map[string]rememberedRelease{}
	c.seasonPins = lru.New(lru.Options[string, map[seasonPinChoice]core.Release]{
		MaxCost: maxSeasonPinReleases,
		Cost: func(_ string, releases map[seasonPinChoice]core.Release) int64 {
			return int64(len(releases))
		},
	})
	c.checks = map[string]HealthResult{}
	c.blocks = map[string]BlockEntry{}
	c.historyMax = opts.HistoryMax
	if c.historyMax <= 0 {
		c.historyMax = defaultHistoryMax
	}
	c.historyAge = opts.HistoryMaxAge
	if c.historyAge <= 0 {
		c.historyAge = defaultHistoryMaxAge
	}
}

// rememberReleases records search results for a title so later owner
// actions and automatic blocklist marks can name the release and title.
func (s *Service) rememberReleases(t *core.Title, results []core.Release) {
	if len(results) == 0 {
		return
	}
	name := ""
	var key core.RatingKey
	if t != nil {
		name, key = consoleTitleName(t), t.Key
	}
	c := &s.con
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rel := range results {
		if rel.ID == "" {
			continue
		}
		if _, ok := c.recent[rel.ID]; !ok {
			c.order = append(c.order, rel.ID)
		}
		c.recent[rel.ID] = rememberedRelease{rel: rel, titleKey: key, titleName: name}
	}
	if over := len(c.order) - maxRememberedReleases; over > 0 {
		for _, id := range c.order[:over] {
			delete(c.recent, id)
		}
		c.order = append([]string(nil), c.order[over:]...)
	}
}

// LookupRelease finds a release by id among recent search results and
// owner pins.
func (s *Service) LookupRelease(id string) (core.Release, bool) {
	rel, _, ok := s.LookupReleaseMeta(id)
	return rel, ok
}

// LookupReleaseMeta finds a release and its associated catalogue key in memory
// (recent search results and owner pins) without touching disk or database.
func (s *Service) LookupReleaseMeta(id string) (core.Release, core.RatingKey, bool) {
	c := &s.con
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.recent[id]; ok {
		return r.rel, r.titleKey, true
	}
	if keys := c.pinsByRelease[id]; len(keys) > 0 {
		p := c.pins[keys[0]]
		return p.Release, p.TitleKey, true
	}
	return core.Release{}, 0, false
}

// consoleTitleName is the owner-facing name of a title: "Show S01E02" for
// episodes, the title otherwise.
func consoleTitleName(t *core.Title) string {
	if t == nil {
		return ""
	}
	if t.Type == core.TypeEpisode || t.Key.Kind() == core.KindEpisode {
		show := t.ShowTitle
		if show == "" {
			show = t.Title
		}
		return fmt.Sprintf("%s S%02dE%02d", show, t.Season, t.Episode)
	}
	if t.Year > 0 {
		return fmt.Sprintf("%s (%d)", t.Title, t.Year)
	}
	return t.Title
}

// ---------------------------------------------------------------------------
// Profiles

// ConsoleProfiles lists the profiles interactive search can rank with:
// the configured profiles, plus ProfileNone and ProfileDownload. def is
// the server's Default profile.
func (s *Service) ConsoleProfiles() (def string, names []string) {
	q := s.qualityCfg()
	for _, p := range q.Profiles {
		if !slices.Contains(names, p.Name) {
			names = append(names, p.Name)
		}
	}
	if p, ok := core.FindProfile(q.Profiles, q.Default); ok {
		return p.Name, names
	}
	if len(names) > 0 {
		return names[0], names
	}
	return "", names
}

// consoleProfile resolves an interactive-search profile name. "" is the
// at-home profile of the title's library (t may be nil), else the Default.
// Profiles are not clamped to any client: the console ranks as a capable
// client would; client gates apply at play.
func (s *Service) consoleProfile(ctx context.Context, name string, t *core.Title) (core.QualityProfile, core.ClientCaps, error) {
	q := s.qualityCfg()
	home := func() core.QualityProfile {
		return evaluate(q, core.ClientCaps{}, nil, titleTarget(t, s.membershipFor(ctx, t))).choice.profile
	}
	switch name {
	case ProfileNone:
		return core.QualityProfile{Name: ProfileNone, AllowHDR: true, AllowDolbyVision: true, AllowCam: true}, core.ClientCaps{}, nil
	case ProfileDownload:
		caps := core.ClientCaps{Download: true}
		// This path bypasses SelectProfile, so snapshot the configured
		// ceiling here too, before the download reshape lowers it.
		return downloadProfile(snapshotConfiguredMaxHeight(copyProfile(home())), caps), caps, nil
	case "":
		return copyProfile(home()), core.ClientCaps{}, nil
	}
	if p, ok := core.FindProfile(q.Profiles, name); ok {
		return copyProfile(p), core.ClientCaps{}, nil
	}
	return core.QualityProfile{}, core.ClientCaps{}, fmt.Errorf("%w: %q", ErrUnknownProfile, name)
}

func copyProfile(p core.QualityProfile) core.QualityProfile {
	p.PreferredLanguages = append([]string(nil), p.PreferredLanguages...)
	p.AllowedQualities = append([]string(nil), p.AllowedQualities...)
	p.QualityOrder = config.CloneQualityOrder(p.QualityOrder)
	if p.CustomFormatScores != nil {
		m := make(map[string]int, len(p.CustomFormatScores))
		for k, v := range p.CustomFormatScores {
			m[k] = v
		}
		p.CustomFormatScores = m
	}
	return p
}

// ---------------------------------------------------------------------------
// Interactive search

// SearchOptions tune an interactive search.
type SearchOptions struct {
	// Profile names the quality profile to rank with: "" for the owner's
	// default, ProfileNone, ProfileDownload, or a configured profile.
	Profile string
	// Fresh bypasses the search cache (the fresh answer is cached).
	Fresh bool
}

// ConsoleRelease is one search result as Resolve would judge it.
type ConsoleRelease struct {
	Origin             *core.ReleaseOrigin   `json:"origin,omitempty"`
	Preferences        *releasepolicy.Result `json:"preferences,omitempty"`
	Release            core.Release          `json:"release"`
	Score              float64               `json:"score"`
	FormatScore        int                   `json:"formatScore"`
	MinimumFormatScore *int                  `json:"minimumFormatScore,omitempty"`
	CustomFormats      []FormatMatch         `json:"customFormats,omitempty"`
	Compatibility      string                `json:"compatibility,omitempty"`
	// Rejected and Reason are Resolve's verdict for this profile.
	Rejected bool   `json:"rejected"`
	Reason   string `json:"reason,omitempty"`
	// Rank is the 1-based position among accepted releases in the order
	// Resolve tries them (the pin first); 0 when rejected.
	Rank               int           `json:"rank,omitempty"`
	Winner             bool          `json:"winner,omitempty"`
	Blocked            bool          `json:"blocked,omitempty"`
	RuntimeRejectionID string        `json:"runtimeRejectionId,omitempty"`
	TitleBlocked       bool          `json:"titleBlocked,omitempty"`
	BlockReason        string        `json:"blockReason,omitempty"`
	Pinned             bool          `json:"pinned,omitempty"`
	Health             *HealthResult `json:"health,omitempty"`
	// Route explains a move by source routing (routing.go).
	Route string `json:"route,omitempty"`
}

// ConsoleRuntimeConsensus reports the two lengths shown in Availability.
type ConsoleRuntimeConsensus struct {
	ReleaseMinutes   int `json:"releaseMinutes"`
	CatalogueMinutes int `json:"catalogueMinutes"`
}

// ConsoleSearch is an interactive search answer.
type ConsoleSearch struct {
	RuntimeConsensus *ConsoleRuntimeConsensus `json:"runtimeConsensus,omitempty"`
	Outcome          core.AttemptOutcome      `json:"outcome,omitzero"`
	TitleKey         core.RatingKey           `json:"titleKey,string"`
	TitleName        string                   `json:"titleName"`
	Profile          string                   `json:"profile"`
	Cached           bool                     `json:"cached"`
	IndexerStatus    string                   `json:"indexerStatus,omitempty"` // failed or partial when some answers are missing
	SearchedAt       time.Time                `json:"searchedAt"`
	Duration         time.Duration            `json:"duration"`
	Winner           string                   `json:"winner,omitempty"`  // release Resolve would try first
	Routing          string                   `json:"routing,omitempty"` // source-routing decision, if any
	Pin              *Pin                     `json:"pin,omitempty"`
	PinNote          string                   `json:"pinNote,omitempty"`
	Releases         []ConsoleRelease         `json:"releases"`
}

// SearchReleases runs the indexer search for a title (reusing candidates
// unless opts.Fresh or the previous search missed) and returns every result with the score,
// custom formats and rejection reason Resolve would give it, plus its
// blocklist, pin and last known health. It never health-checks.
func (s *Service) SearchReleases(ctx context.Context, t *core.Title, opts SearchOptions) (answer *ConsoleSearch, searchErr error) {
	if t == nil {
		return nil, fmt.Errorf("resolver: nil title")
	}
	started := time.Now()
	ctx, queries := core.WithSearchLog(ctx)
	trace := Trace{At: s.now(), TitleKey: t.Key, ShowKey: t.EpisodeShowKey(), TitleName: consoleTitleName(t), Profile: opts.Profile}
	defer func() {
		trace.TotalDuration = time.Since(started)
		trace.Queries, trace.QueriesDropped = queries.Queries()
		if answer != nil {
			trace.Winner = answer.Winner
		}
		if searchErr != nil {
			trace.Err = logredact.Source(searchErr.Error())
		}
		trace.Outcome = resolveAttemptOutcome("search", t, trace, searchErr)
		recordCandidateOutcomes(&trace)
		if answer != nil {
			answer.Outcome = trace.Outcome
		}
		s.queueHistory(trace, nil)
	}()
	if s.indexer == nil && s.vault == nil {
		return nil, fmt.Errorf("resolver: no indexer configured")
	}
	profile, caps, err := s.consoleProfile(ctx, opts.Profile, t)
	if err != nil {
		return nil, err
	}
	sreq := s.searchRequest(ctx, t)
	req := core.ResolveRequest{Title: t, Client: caps}
	trace.Profile = profile.Name
	start := time.Now()
	results, online, err := s.consoleCandidates(ctx, req, &sreq, profile, opts, nil)
	trace.SearchDuration = time.Since(start)
	if err != nil {
		return nil, err
	}
	out := &ConsoleSearch{TitleKey: t.Key, TitleName: consoleTitleName(t), Profile: profile.Name,
		Cached: online.cached, IndexerStatus: online.status(), SearchedAt: s.now(), Duration: time.Since(start), Releases: []ConsoleRelease{}}
	if online.err == nil && len(online.results) > 0 {
		s.observeSearchResults(ctx, t, online.results)
	}
	s.rememberReleases(t, results)
	var pinned *core.Release
	if p, ok := s.PinFor(t.Key); ok {
		out.Pin = &p
	}
	pin, note := s.pinForResolve(req)
	out.PinNote = note
	if pin != nil {
		pinned = &pin.Release
		if !slices.ContainsFunc(results, func(rel core.Release) bool { return sameConsoleSource(rel, *pinned) }) {
			results = append(results, withRelease(nil, *pinned)...)
		}
	}
	cands, _, err := s.rankCandidatesWith(ctx, req, sreq, profile, results, &trace, "", rankEnv{
		consolePin: pinned, allowReleaseTitleSync: releaseTitleLastResortAllowed(ctx, req),
		allowReleaseTitleWarm: releaseTitleWarmAllowed(ctx, req),
	})
	if err != nil {
		return nil, err
	}
	// Candidates retain the exact trace row that admitted them, even when
	// multiple indexers return the same ID or ranking retargets a pack.
	if i := slices.IndexFunc(cands, func(c candidate) bool { return trace.Candidates[c.trace].Pinned }); i > 0 {
		pinnedCandidate := cands[i]
		copy(cands[1:i+1], cands[:i])
		cands[0] = pinnedCandidate
	}
	rank := make([]int, len(trace.Candidates))
	for i, c := range cands {
		rank[c.trace] = i + 1
	}
	trace.ranked = cands
	if len(cands) > 0 {
		out.Winner = cands[0].rel.ID
		// New candidates revoke an old negative verdict; they are not yet
		// health-verified. Let the next Play validate them normally instead
		// of returning the earlier failure for the rest of its cooloff.
		if e, known := s.getAvailability(ctx, int64(t.Key)); known && !e.available {
			if err := s.forgetAvailability(ctx, t.Key); err != nil {
				s.log.Warn("resolver: clearing stale unavailability failed", "title", t.Key, "err", err)
			}
		}
	}
	out.Routing = trace.Routing
	// rankCandidates writes one trace row per result, in result order.
	for i, ct := range trace.Candidates {
		rel := results[i]
		cr := ConsoleRelease{Preferences: ct.Preferences, Release: rel, Score: ct.Score, CustomFormats: ct.CustomFormats,
			Compatibility: ct.CompatibilityReason, Rejected: ct.Rejected, Reason: ct.Reason,
			MinimumFormatScore: ct.MinimumFormatScore, Rank: rank[i], Winner: rank[i] == 1, Pinned: ct.Pinned, Route: ct.Route}
		// Rejected releases are scored too, so the owner can compare.
		pol := releasepolicy.Result{}
		if ct.Preferences != nil {
			pol = *ct.Preferences
		}
		if sc, err := s.scoreRelease(rel, profile, caps, t, pol, formatFacts{}); err == nil {
			cr.FormatScore = sc.counted
			if ct.Rejected {
				cr.Score, cr.CustomFormats = float64(sc.total), sc.matches
			}
		}
		if old := s.consoleRuntimeRejection(t.Key, rel); cr.Rejected && old.RuntimeRejection != "" {
			cr.RuntimeRejectionID = old.ID
			cr.Reason = old.RuntimeRejection
			cr.MinimumFormatScore = nil
		}
		cr.Release.Score = cr.Score
		s.annotateReleaseHealth(ctx, &cr)
		out.Releases = append(out.Releases, cr)
	}
	out.Releases = s.addTitleBlocks(t.Key, out.Releases)
	sort.SliceStable(out.Releases, func(i, j int) bool {
		a, b := out.Releases[i], out.Releases[j]
		if (a.Rank > 0) != (b.Rank > 0) {
			return a.Rank > 0
		}
		if a.Rank > 0 {
			return a.Rank < b.Rank
		}
		return a.Score > b.Score
	})
	return out, nil
}

type consoleOnline struct {
	results []core.Release
	packs   []core.Release
	err     error
	cached  bool
	partial bool
}

// consoleCandidates merges the candidates for one title. A season can supply
// its prefetched online answer and shared packs to avoid a second lookup.
func (s *Service) consoleCandidates(ctx context.Context, req core.ResolveRequest, search *core.SearchRequest, profile core.QualityProfile, opts SearchOptions, batch *consoleOnline) ([]core.Release, consoleOnline, error) {
	localSearch := *search
	var online consoleOnline
	if batch != nil {
		online = *batch
	} else if s.indexer != nil {
		fresh := opts.Fresh || s.searchNeedsRefresh(ctx, req.Title, *search)
		searchCtx := withSeasonSplit(ctx, wantedAudio(profile, nil, s.catalogLanguage()), req.Title)
		searchCtx, coverage := core.WithSearchCoverage(searchCtx)
		online.results, online.cached, online.err = s.searchConsoleTitle(searchCtx, req, search, profile, fresh, opts.Fresh)
		online.partial = opts.Fresh && coverage.Incomplete()
	}
	if err := ctx.Err(); err != nil {
		return nil, online, err
	}
	results := slices.Clone(s.stripNativeLocalFiles(online.results))
	kept, _, _, _ := s.libraryCandidates(ctx, req, localSearch, profile, "", nil, true)
	for _, rel := range s.stripNativeLocalFiles(kept) {
		results = withRelease(results, rel)
	}
	results = s.menuLocalFiles(ctx, req, results)
	for _, raw := range online.packs {
		rel := retargetPack(raw, *search)
		if len(rel.TorrentFiles) > 0 {
			files := make([]debrid.File, 0, len(rel.TorrentFiles))
			for _, file := range rel.TorrentFiles {
				files = append(files, debrid.File{Path: file.Path, Size: file.Size})
			}
			if _, err := debrid.ChooseFile(files, rel.Target); err != nil {
				continue
			}
		}
		results = withRelease(results, rel)
	}
	if len(results) == 0 {
		return results, online, online.err
	}
	// Keep the pinned binding when the same file is shared by multiple
	// libraries. Other bindings remain available for saved playback choices.
	representatives := make(map[string]string)
	if pin, ok := s.PinFor(req.Title.Key); ok {
		for _, rel := range results {
			if rel.ID == pin.Release.ID && rel.LocalFileIdentity != "" {
				representatives[rel.LocalFileIdentity] = rel.ID
				break
			}
		}
	}
	results = slices.DeleteFunc(results, func(rel core.Release) bool {
		if rel.LocalFileIdentity == "" {
			return false
		}
		kept, ok := representatives[rel.LocalFileIdentity]
		if !ok {
			representatives[rel.LocalFileIdentity] = rel.ID
		}
		return ok && kept != rel.ID
	})
	return results, online, nil
}

func (online consoleOnline) status() string {
	if online.err != nil {
		return "failed"
	}
	if online.partial {
		return "partial"
	}
	return ""
}

func sameConsoleSource(a, b core.Release) bool {
	return a.ID == b.ID && cmp.Or(a.IndexerID, a.Indexer) == cmp.Or(b.IndexerID, b.Indexer)
}

func (s *Service) searchConsoleTitle(ctx context.Context, req core.ResolveRequest, sreq *core.SearchRequest, profile core.QualityProfile, fresh, exhaustive bool) ([]core.Release, bool, error) {
	if exhaustive || usesPluginRanking(profile) {
		return s.searchWithNumbering(ctx, sreq, fresh)
	}
	initialReq := *sreq
	usable := func(rows []core.Release) bool {
		rows = s.normalizeSearchResults(initialReq, s.stripNativeLocalFiles(rows))
		ranked, _, err := s.rankCandidatesLocal(core.WithLocalResponse(ctx), req, initialReq, profile, rows, nil, "", false)
		return err == nil && slices.ContainsFunc(ranked, func(c candidate) bool {
			return !s.isBadRelease(c.rel)
		})
	}
	short, stop, found := newznab.UntilConsoleMatch(ctx, usable)
	results, cached, err := s.searchWithNumbering(short, sreq, fresh)
	matched := found()
	stop()
	// Transport and debrid policy can remove a candidate after the source
	// returns it. Give the alternates their turn in that case.
	if matched && ctx.Err() == nil && !usable(results) {
		*sreq = initialReq
		return s.searchWithNumbering(ctx, sreq, fresh)
	}
	return results, cached, err
}

const (
	seasonSearchParallel   = 4
	seasonDiscoveryBudget  = 45 * time.Second
	minSeasonEpisodeBudget = 12 * time.Second
)

// ConsoleSeasonPack is a season pack whose targeted episode files can be pinned
// across a season in one action.
type ConsoleSeasonPack struct {
	Origin          *core.ReleaseOrigin `json:"origin,omitempty"`
	ID              string              `json:"id"`
	Name            string              `json:"name"`
	Indexer         string              `json:"indexer"`
	Size            int64               `json:"size"`
	Info            core.ReleaseInfo    `json:"info"`
	Score           float64             `json:"score"`
	FormatScore     int                 `json:"formatScore"`
	EpisodeReleases map[string]string   `json:"episodeReleases"`
}

// ConsoleSeasonEpisode is one episode's accepted candidates for bulk pinning.
type ConsoleSeasonEpisode struct {
	Key      core.RatingKey   `json:"key,string"`
	Season   int              `json:"season"`
	Episode  int              `json:"episode"`
	Title    string           `json:"title"`
	Aired    string           `json:"aired,omitempty"`
	Winner   string           `json:"winner,omitempty"`
	Pin      *Pin             `json:"pin,omitempty"`
	Releases []ConsoleRelease `json:"releases"`
}

// ConsoleSeasonSearch is an interactive search answer across a season's episodes.
type ConsoleSeasonSearch struct {
	PinSearch  string                 `json:"pinSearch,omitempty"`
	SeasonKey  core.RatingKey         `json:"seasonKey,string"`
	ShowKey    core.RatingKey         `json:"showKey,string,omitempty"`
	TitleName  string                 `json:"titleName"`
	Season     int                    `json:"season"`
	Profile    string                 `json:"profile"`
	SearchedAt time.Time              `json:"searchedAt"`
	Duration   time.Duration          `json:"duration"`
	Partial    bool                   `json:"partial,omitempty"`
	Packs      []ConsoleSeasonPack    `json:"packs"`
	Episodes   []ConsoleSeasonEpisode `json:"episodes"`
}

func consoleSeasonTitleName(season *core.Title, episodes []core.Title) string {
	show := ""
	num := 0
	label := ""
	if season != nil {
		show = season.ShowTitle
		if show == "" && season.Type == core.TypeShow {
			show = season.Title
		}
		num = season.Season
		if season.Type == core.TypeSeason {
			label = season.Title
		}
	}
	if show == "" && len(episodes) > 0 {
		show = episodes[0].ShowTitle
		if num == 0 {
			num = episodes[0].Season
		}
	}
	if label == "" {
		if num == 0 {
			label = "Specials"
		} else {
			label = fmt.Sprintf("Season %d", num)
		}
	}
	if show != "" {
		return show + " · " + label
	}
	return label
}

// SeasonReleases searches and ranks candidates for every aired episode in a
// season, plus any discovered season packs targeted per episode, and remembers
// every candidate so the owner can pin the season in one action.
func (s *Service) SeasonReleases(ctx context.Context, season *core.Title, episodes []core.Title, opts SearchOptions) (*ConsoleSeasonSearch, error) {
	ctx = withAlternateTVDBLookupBudget(ctx)
	if s.indexer == nil && s.vault == nil {
		return nil, fmt.Errorf("resolver: no indexer configured")
	}
	profile, caps, err := s.consoleProfile(ctx, opts.Profile, season)
	if err != nil {
		return nil, err
	}
	var seasonKey, showKey core.RatingKey
	seasonNum := 0
	if season != nil {
		seasonKey = season.Key
		showKey = season.ShowKey
		seasonNum = season.Season
	}
	// A source that answers whole seasons is asked once for this view.
	ctx = core.WithSeasonLookup(ctx)
	start := time.Now()
	cutoff := s.now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	eps := make([]core.Title, 0, len(episodes))
	for _, ep := range episodes {
		if ep.Key.Kind() != core.KindEpisode {
			continue
		}
		if !ep.Released.IsZero() && !ep.Released.Before(cutoff) {
			continue
		}
		eps = append(eps, ep)
	}
	sort.Slice(eps, func(i, j int) bool {
		if eps[i].Season != eps[j].Season {
			return eps[i].Season < eps[j].Season
		}
		if eps[i].Episode != eps[j].Episode {
			return eps[i].Episode < eps[j].Episode
		}
		return eps[i].Key < eps[j].Key
	})
	if seasonNum == 0 && len(eps) > 0 {
		seasonNum = eps[0].Season
	}
	if seasonKey == 0 && len(eps) > 0 {
		seasonKey = eps[0].Key.Parent()
	}
	if showKey == 0 && seasonKey.Kind() == core.KindSeason {
		showKey = seasonKey.Parent()
	}
	out := &ConsoleSeasonSearch{
		SeasonKey:  seasonKey,
		ShowKey:    showKey,
		TitleName:  consoleSeasonTitleName(season, eps),
		Season:     seasonNum,
		Profile:    profile.Name,
		SearchedAt: s.now(),
		Packs:      []ConsoleSeasonPack{},
		Episodes:   make([]ConsoleSeasonEpisode, 0, len(eps)),
	}
	if len(eps) == 0 {
		out.Duration = time.Since(start)
		return out, nil
	}

	// Leave time for ranking and encoding before the drawer's HTTP deadline.
	discovery, stopDiscovery := context.WithTimeout(ctx, seasonDiscoveryBudget)
	defer stopDiscovery()
	sreqs := make([]core.SearchRequest, len(eps))
	for i := range eps {
		sreqs[i] = s.searchRequest(discovery, &eps[i])
	}

	fetched := make([]consoleOnline, len(eps))
	var rescuePacks []core.Release
	packCtx, packCoverage := core.WithSearchCoverage(discovery)
	var wg sync.WaitGroup

	// The pack search gets its own copy: episode searches rewrite their
	// request in place (searchWithNumbering) while this one runs.
	packReq := sreqs[0]
	wg.Go(func() {
		if s.indexer != nil {
			rescuePacks = s.searchSeasonPacks(packCtx, packReq, opts.Fresh)
		}
	})

	// Queue episodes in order and limit how long each can occupy a worker.
	// A slow first wave otherwise holds all four slots for up to 60 seconds.
	jobs := make(chan int, len(eps))
	for i := range eps {
		jobs <- i
	}
	close(jobs)
	waves := (len(eps) + seasonSearchParallel - 1) / seasonSearchParallel
	episodeBudget := max(minSeasonEpisodeBudget, seasonDiscoveryBudget/time.Duration(waves))
	for range min(seasonSearchParallel, len(eps)) {
		wg.Go(func() {
			for i := range jobs {
				episodeCtx, stopEpisode := context.WithTimeout(discovery, episodeBudget)
				episodeCtx, coverage := core.WithSearchCoverage(episodeCtx)
				resolve := core.ResolveRequest{Title: &eps[i], Client: caps}
				var results []core.Release
				var err error
				if s.indexer != nil {
					results, _, err = s.searchConsoleTitle(episodeCtx, resolve, &sreqs[i], profile, opts.Fresh, opts.Fresh)
				}
				if episodeCtx.Err() != nil && len(results) == 0 {
					err = episodeCtx.Err()
				}
				fetched[i] = consoleOnline{results: results, err: err, partial: episodeCtx.Err() != nil || coverage.Incomplete()}
				stopEpisode()
			}
		})
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out.Partial = packCoverage.Incomplete() || discovery.Err() != nil || slices.ContainsFunc(fetched, func(f consoleOnline) bool {
		return f.partial || f.err != nil
	})
	stopDiscovery()

	var rawPacks []core.Release
	seenPack := map[string]bool{}
	collectPack := func(rel core.Release) {
		if !rel.Info.FullSeason {
			return
		}
		pk := packIdentity(rel)
		if pk == "" || seenPack[pk] {
			return
		}
		seenPack[pk] = true
		rawPacks = append(rawPacks, rel)
	}
	for _, rel := range rescuePacks {
		collectPack(rel)
	}
	for _, f := range fetched {
		for _, rel := range f.results {
			collectPack(rel)
		}
	}

	merged := make([][]core.Release, len(eps))
	var lookupErr error
	haveCandidates := false
	for i := range eps {
		req := core.ResolveRequest{Title: &eps[i], Client: caps}
		fetched[i].packs = rawPacks
		results, _, err := s.consoleCandidates(ctx, req, &sreqs[i], profile, opts, &fetched[i])
		merged[i] = results
		haveCandidates = haveCandidates || len(results) > 0
		// Prefer a failure that names a cause when every episode is empty.
		if err != nil && (lookupErr == nil || errors.Is(lookupErr, context.DeadlineExceeded)) {
			lookupErr = err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !haveCandidates && lookupErr != nil {
		return nil, lookupErr
	}

	packMap := map[string]*ConsoleSeasonPack{}
	var packOrder []string

	for i := range eps {
		ep := &eps[i]
		results := merged[i]
		s.rememberReleases(ep, results)
		if s.searchObserved != nil || s.persistSearch != nil {
			// Derived season entries and kept copies are not episode search observations.
			lookup := core.SeasonLookupFrom(ctx)
			s.observeSearchResults(ctx, ep, slices.DeleteFunc(slices.Clone(results), func(r core.Release) bool {
				return r.IndexerID == "vault" || lookup.Derived(r.GUID)
			}))
		}
		req := core.ResolveRequest{Title: ep, Client: caps}
		epOut := ConsoleSeasonEpisode{
			Key:      ep.Key,
			Season:   ep.Season,
			Episode:  ep.Episode,
			Title:    ep.Title,
			Releases: []ConsoleRelease{},
		}
		if !ep.Released.IsZero() {
			epOut.Aired = ep.Released.Format("2006-01-02")
		}
		if p, ok := s.PinFor(ep.Key); ok {
			epOut.Pin = &p
		}
		pinID := ""
		if pin, _ := s.pinForResolve(req); pin != nil {
			pinID = pin.Release.ID
			results = withRelease(results, pin.Release)
		}
		var trace Trace
		cands, _, err := s.rankCandidatesLocal(ctx, req, sreqs[i], profile, results, &trace, pinID, true)
		if err != nil {
			return nil, err
		}
		cands = pinFirst(cands, pinID)
		rank := map[string]int{}
		for idx, c := range cands {
			rank[c.rel.ID] = idx + 1
		}
		if len(cands) > 0 {
			epOut.Winner = cands[0].rel.ID
			if e, known := s.getAvailability(ctx, int64(ep.Key)); known && !e.available {
				_ = s.forgetAvailability(ctx, ep.Key)
			}
		}
		episodePackRanks := make(map[string]int)
		for ri, ct := range trace.Candidates {
			rel := results[ri]
			if ct.Rejected && !ct.Pinned && ct.Reason != core.ReasonNotMediaFile {
				continue
			}
			cr := ConsoleRelease{
				Preferences:        ct.Preferences,
				Release:            rel,
				Score:              ct.Score,
				CustomFormats:      ct.CustomFormats,
				Compatibility:      ct.CompatibilityReason,
				Rejected:           ct.Rejected,
				Reason:             ct.Reason,
				MinimumFormatScore: ct.MinimumFormatScore,
				Rank:               rank[rel.ID],
				Winner:             rel.ID == epOut.Winner && !ct.Rejected,
				Pinned:             ct.Pinned,
				Route:              ct.Route,
			}
			pol := releasepolicy.Result{}
			if ct.Preferences != nil {
				pol = *ct.Preferences
			}
			if sc, err := s.scoreRelease(rel, profile, caps, ep, pol, formatFacts{}); err == nil {
				cr.FormatScore = sc.counted
				if ct.Rejected {
					cr.Score, cr.CustomFormats = float64(sc.total), sc.matches
				}
			}
			cr.Release.Score = cr.Score
			s.annotateReleaseHealth(ctx, &cr)
			epOut.Releases = append(epOut.Releases, cr)
			if !ct.Rejected && rel.Info.FullSeason {
				pk := packIdentity(rel)
				entry, exists := packMap[pk]
				if !exists {
					entry = &ConsoleSeasonPack{
						ID:              pk,
						Name:            rel.Name,
						Indexer:         rel.Indexer,
						Origin:          rel.Origin,
						Size:            rel.Size,
						Info:            rel.Info,
						Score:           cr.Score,
						FormatScore:     cr.FormatScore,
						EpisodeReleases: map[string]string{},
					}
					packMap[pk] = entry
					packOrder = append(packOrder, pk)
				} else if cr.Score > entry.Score {
					entry.Score = cr.Score
					entry.FormatScore = cr.FormatScore
				}
				if previous, exists := episodePackRanks[pk]; !exists || (cr.Rank > 0 && (previous == 0 || cr.Rank < previous)) {
					entry.EpisodeReleases[ep.Key.String()] = rel.ID
					episodePackRanks[pk] = cr.Rank
				}
			}
		}
		sort.SliceStable(epOut.Releases, func(aIdx, bIdx int) bool {
			a, b := epOut.Releases[aIdx], epOut.Releases[bIdx]
			if (a.Rank > 0) != (b.Rank > 0) {
				return a.Rank > 0
			}
			if a.Rank > 0 {
				return a.Rank < b.Rank
			}
			return a.Score > b.Score
		})
		out.Episodes = append(out.Episodes, epOut)
	}

	for _, pk := range packOrder {
		if p := packMap[pk]; len(p.EpisodeReleases) > 0 {
			out.Packs = append(out.Packs, *p)
		}
	}
	sort.SliceStable(out.Packs, func(i, j int) bool {
		if len(out.Packs[i].EpisodeReleases) != len(out.Packs[j].EpisodeReleases) {
			return len(out.Packs[i].EpisodeReleases) > len(out.Packs[j].EpisodeReleases)
		}
		return out.Packs[i].Score > out.Packs[j].Score
	})
	out.Duration = time.Since(start)
	return out, nil
}

// ---------------------------------------------------------------------------
// Health

// HealthResult is the last known health of a release.
type HealthResult struct {
	ReleaseID string        `json:"releaseId"`
	CheckedAt time.Time     `json:"checkedAt"`
	Healthy   bool          `json:"healthy"`
	Reason    string        `json:"reason,omitempty"`
	Duration  time.Duration `json:"duration,omitempty"`
	// Source is "check" (an owner check), "verified" (passed during resolution),
	// "blocked" (on the blocklist), or "rejected" (ineligible before article checks).
	Source string `json:"source"`
	// Blocked reports the check put the release on the blocklist.
	Blocked bool `json:"blocked,omitempty"`
}

func (s *Service) annotateReleaseHealth(ctx context.Context, row *ConsoleRelease) {
	row.BlockReason, row.Blocked = s.badReasonRelease(row.Release)
	if row.Rejected && row.Reason == core.ReasonNotMediaFile {
		row.Health = &HealthResult{ReleaseID: row.Release.ID, Reason: row.Reason, Source: "rejected"}
		return
	}
	row.Health = s.consoleHealth(ctx, row.Release, row.BlockReason, row.Blocked)
	if info, ok := s.probedMediaIn(ctx, row.Release); ok {
		row.Release.Size = core.VersionPayloadSize(row.Release.Size, info)
	}
}

// consoleHealth reports the latest owner check first, then the current block,
// then automatic verification. Eligibility is reported separately from health.
func (s *Service) consoleHealth(ctx context.Context, rel core.Release, blockReason string, blocked bool) *HealthResult {
	id := rel.ID
	s.con.mu.Lock()
	check, checked := s.con.checks[id]
	s.con.mu.Unlock()
	if checked {
		return &check
	}
	if blocked {
		return &HealthResult{ReleaseID: id, Reason: blockReason, Source: "blocked"}
	}
	if at, ok := s.verifiedAtRelease(ctx, rel); ok {
		return &HealthResult{ReleaseID: id, CheckedAt: at, Healthy: true, Source: "verified"}
	}
	return nil
}

// CheckRelease health-checks one release on demand (a fresh check, never
// the verified cache): FetchNZB plus the health checker, exactly as
// resolution validates a candidate. A pass refreshes the verified cache;
// a definitive failure (missing or corrupt articles, a rejected release)
// is blocklisted automatically like a failed optimistic check. Transient
// failures are reported but change nothing. titleKey, when known, names
// the title for the blocklist.
// consoleUnscopedReason is the answer to a check that met a provider
// lockout or a provider change.
const consoleUnscopedReason = "not checked: a provider is locked out or the providers changed; nothing recorded"

func (s *Service) CheckRelease(ctx context.Context, releaseID string, titleKey core.RatingKey) (HealthResult, error) {
	// A release ID can be shared by pins targeting different files.
	// Without a title, only a single matching pin is unambiguous.
	s.con.mu.Lock()
	keys := s.con.pinsByRelease[releaseID]
	releasePinned := len(keys) > 0
	if titleKey == 0 && len(keys) == 1 {
		titleKey = keys[0]
	}
	pin, hasPin := s.con.pins[titleKey]
	s.con.mu.Unlock()
	rel, ok := s.LookupRelease(releaseID)
	hasPinnedRelease := hasPin && pin.Release.ID == releaseID
	if hasPinnedRelease {
		rel, ok = pin.Release, true
	}
	if !ok {
		return HealthResult{}, ErrUnknownRelease
	}
	start := time.Now()
	rejectExecutable := func() (HealthResult, error) {
		if err := ctx.Err(); err != nil {
			return HealthResult{}, err
		}
		s.rememberExecutableRelease(ctx, rel)
		res := HealthResult{ReleaseID: releaseID, Reason: core.ReasonNotMediaFile, Source: "rejected", CheckedAt: s.now(), Duration: time.Since(start)}
		s.rememberHealthResult(res)
		return res, nil
	}
	if s.ExecutableRelease(rel) {
		return rejectExecutable()
	}
	if rel.Protocol == core.ProtocolHTTP {
		if err := ctx.Err(); err != nil {
			return HealthResult{}, err
		}
		if reason, bad := s.badReasonRelease(rel); bad {
			return HealthResult{ReleaseID: releaseID, Reason: reason, Source: "blocked"}, nil
		}
		// This checks the descriptor only. Playback opens the link and records
		// actual failures. A manual check cannot block a stream it hasn't opened.
		result := HealthResult{ReleaseID: releaseID, Source: "check", CheckedAt: s.now()}
		switch {
		case rel.StreamURL == "":
			result.Reason = core.ErrSourceUnavailable.Error()
		case len(rel.DebridUncached) > 0 && !core.OnDemandCached(rel):
			result.Reason = core.ErrNotCached.Error()
		default:
			result.Healthy = true
		}
		s.rememberHealthResult(result)
		return result, nil
	}
	if rel.Protocol == core.ProtocolTorrent {
		ctx = core.WithReleaseHealthCheck(ctx)
	}
	vkey := vault.KeyOf(rel)
	deadHere := false
	if vkey == "" && s.deadHereKey != nil && s.vault != nil && s.indexer != nil {
		// Play refuses a release whose stored copy a check proved dead on
		// these providers; the owner's check tests that stored copy again,
		// without a new download, and records the result on it.
		k, err := s.deadHereKey(ctx, rel)
		if err != nil {
			return HealthResult{}, err
		}
		vkey, deadHere = k, k != ""
	}
	if s.indexer == nil && (vkey == "" || s.vault == nil || rel.Protocol == core.ProtocolTorrent) {
		return HealthResult{}, fmt.Errorf("resolver: no indexer configured")
	}
	res := HealthResult{ReleaseID: releaseID, Source: "check"}
	// unscoped answers an article check that met a provider lockout or a
	// provider change: it proves nothing about the providers, so nothing
	// is recorded, remembered, blocked or cleared.
	unscoped := func() HealthResult {
		return HealthResult{ReleaseID: releaseID, Source: "check", Reason: consoleUnscopedReason, CheckedAt: s.now(), Duration: time.Since(start)}
	}
	definitive := false
	var checked bool // the verdict came from an article check
	var scope string
	var nzb []byte
	var vaultRec *vault.Record
	var err error
	if deadHere {
		// The stored copy, read through Play's own entry for this release:
		// the same content policy, pack narrowing and descriptor checks,
		// from the vault only, and not counted as a use of the copy.
		stored := rel
		stored.IndexerID, stored.GUID = vault.IndexerID, "vault:"+string(vkey)
		nzb, err = s.FetchPlaybackNZB(vault.WithUncountedRead(ctx), stored, s.indexer.FetchNZB)
		if err != nil && !errors.Is(err, core.ErrNotMediaFile) {
			if ctx.Err() != nil {
				return HealthResult{}, ctx.Err()
			}
			// Neither a storage problem nor a policy refusal is a verdict on
			// the articles: nothing is downloaded, recorded or blocked, and
			// the Dead stays.
			return HealthResult{}, fmt.Errorf("resolver: stored copy of %q: %w", rel.Name, err)
		}
		if err == nil && s.health == nil {
			// Without a health checker the verifier samples the document
			// just read, as for any stored record; with neither, nothing
			// can check it.
			if s.verifier == nil {
				return HealthResult{}, fmt.Errorf("resolver: stored copy of %q: no article check configured", rel.Name)
			}
			if vaultRec, err = storedCopyRecord(vkey, nzb); err != nil {
				return HealthResult{}, fmt.Errorf("resolver: stored copy of %q: %w", rel.Name, err)
			}
		}
	} else if vkey != "" && s.vault != nil && rel.Protocol != core.ProtocolTorrent {
		vaultRec, err = s.vault.Get(ctx, vkey)
		if err == nil && vaultRec != nil && vaultRec.Kind == vault.KindUsenet && len(vaultRec.XML) > 0 {
			nzb = vaultRec.XML
		} else if s.indexer != nil {
			vaultRec = nil
			nzb, err = s.indexer.FetchNZB(ctx, rel)
		} else if err == nil {
			err = vault.ErrPayloadMissing
		}
	} else {
		nzb, err = s.indexer.FetchNZB(ctx, rel)
	}
	var extraKeys []string
	if err == nil {
		rel, extraKeys = s.learnReleaseContent(ctx, titleKey, rel, nzb)
	}
	switch {
	case rel.ExecutablePayload || errors.Is(err, core.ErrNotMediaFile):
		return rejectExecutable()
	case err != nil:
		res.Reason = "nzb fetch: " + err.Error()
		definitive = permanentGrabFailure(err)
	case s.health == nil && vkey != "" && vaultRec != nil && s.verifier != nil:
		before, locked := s.checkScope()
		if locked {
			return unscoped(), nil
		}
		healthy, verr := vault.VerifyRecord(ctx, vaultRec, s.verifier)
		if _, current := s.landedScope(before, false); !current {
			return unscoped(), nil
		}
		if verr == nil {
			checked, scope = true, before
		}
		switch {
		case errors.Is(verr, core.ErrNotMediaFile):
			return rejectExecutable()
		case healthy && verr == nil:
			res.Healthy = true
			s.markVerifiedKeys(ctx, s.allVerificationKeys(rel, extraKeys...))
		case verr == nil:
			res.Reason, definitive = "health: missing articles", true
		default:
			res.Reason, definitive = verr.Error(), permanentFailure(verr)
		}
	case s.health == nil:
		res.Healthy = true
		res.Reason = "no health checker configured"
	default:
		articles := rel.Protocol != core.ProtocolTorrent
		before, locked := s.checkScope()
		if articles && locked {
			return unscoped(), nil
		}
		healthy, herr := core.CheckReleaseHealth(ctx, s.health, releaseID, nzb)
		if _, current := s.landedScope(before, false); articles && !current {
			return unscoped(), nil
		}
		// Sampled articles the providers lack are an article verdict too.
		if (herr == nil || errors.Is(herr, core.ErrArticleMissing)) && articles {
			checked, scope = true, before
		}
		switch {
		case errors.Is(herr, core.ErrNotMediaFile):
			return rejectExecutable()
		case healthy && herr == nil:
			res.Healthy = true
			keys := s.allVerificationKeys(rel, extraKeys...)
			s.markVerifiedKeys(ctx, keys)
			if pin, ok := s.PinFor(titleKey); ok && pin.Fallback && pin.Release.ID == releaseID {
				// Let the next Auto try the checked preference, even after a restart.
				s.forgetFailedGrabs(ctx, keys)
				if urlKey, nzbHash, contentID := s.usenetVerdictKeys(rel, nzb); urlKey != "" || nzbHash != "" || contentID != "" {
					s.usenetVerdicts.Delete(urlKey, nzbHash, contentID)
				}
			}
		case herr == nil:
			res.Reason, definitive = "health: unhealthy", true
		default:
			res.Reason, definitive = herr.Error(), permanentFailure(herr)
		}
	}
	if ctx.Err() != nil {
		return HealthResult{}, ctx.Err()
	}
	res.CheckedAt, res.Duration = s.now(), time.Since(start)
	if res.Healthy || definitive {
		s.recordReputation(ctx, rel.Indexer, res.Healthy)
	}
	if vkey != "" && s.vault != nil && (res.Healthy || definitive) {
		health := vault.HealthOK
		if definitive {
			health = vault.HealthDead
		}
		var err error
		if checked { // an article check: tied to the providers it ran on
			if scope, current := s.landedScope(scope, false); current {
				err = vault.MarkChecked(ctx, s.vault, vkey, health, scope)
			}
		} else {
			err = s.vault.MarkHealth(ctx, vkey, health)
		}
		if err != nil {
			return HealthResult{}, err
		}
	}
	if definitive && !releasePinned {
		s.rememberTitleFor(rel, titleKey)
		if err := s.MarkBad(ctx, releaseID, "owner health check: "+res.Reason); err != nil {
			return HealthResult{}, err
		}
		res.Blocked = true
	}
	s.rememberHealthResult(res)
	status, reason := PinHealthy, ""
	switch {
	case definitive:
		status, reason = PinUnhealthy, res.Reason
	case !res.Healthy:
		status, reason = PinUnavailable, res.Reason
	}
	if hasPinnedRelease {
		s.notePin(ctx, titleKey, releaseID, status, reason)
	}
	return res, nil
}

// storedCopyRecord is the document read for a stored copy, in the form the
// article verifier samples.
func storedCopyRecord(k vault.Key, data []byte) (*vault.Record, error) {
	doc, err := nzb.Parse(data)
	if err != nil {
		return nil, err
	}
	return &vault.Record{Key: k, Kind: vault.KindUsenet, NZB: doc}, nil
}

func (s *Service) rememberHealthResult(res HealthResult) {
	s.con.mu.Lock()
	if len(s.con.checks) >= maxHealthResults {
		oldest := ""
		var at time.Time
		for id, h := range s.con.checks {
			if oldest == "" || h.CheckedAt.Before(at) {
				oldest, at = id, h.CheckedAt
			}
		}
		delete(s.con.checks, oldest)
	}
	s.con.checks[res.ReleaseID] = res
	s.con.mu.Unlock()
}

// rememberTitleFor attaches a title to a remembered release that has none.
func (s *Service) rememberTitleFor(rel core.Release, key core.RatingKey) {
	if key == 0 {
		return
	}
	s.con.mu.Lock()
	defer s.con.mu.Unlock()
	if r, ok := s.con.recent[rel.ID]; ok && r.titleKey == 0 {
		r.titleKey = key
		s.con.recent[rel.ID] = r
	}
}

// ---------------------------------------------------------------------------
// Forget

// Forget clears what the resolver remembers about a title's search: its
// availability answer (and cool-off) and its cached search results, so
// the next play or search asks the indexers afresh.
func (s *Service) Forget(ctx context.Context, t *core.Title) error {
	if t == nil {
		return fmt.Errorf("resolver: nil title")
	}
	req := searchRequestFor(t)
	s.bgMu.Lock()
	s.mu.Lock()
	s.forgetSearchLocked(req)
	for k := range s.recentWarmPicks {
		if k.title == t.Key {
			delete(s.recentWarmPicks, k)
		}
	}
	for k := range s.recentAutoSelections {
		if k.title == t.Key {
			delete(s.recentAutoSelections, k)
		}
	}
	delete(s.avail, int64(t.Key))
	s.mu.Unlock()
	s.bgMu.Unlock()
	if err := s.forgetReleaseSet(ctx, t.Key); err != nil {
		return err
	}
	s.InvalidateDetailVariants()
	return s.forgetAvailability(ctx, t.Key)
}

// ForgetPlayback clears the title-level search and the evidence that could
// immediately select a previous copy again without a new playback check.
func (s *Service) ForgetPlayback(ctx context.Context, t *core.Title) error {
	if t == nil {
		return fmt.Errorf("resolver: nil title")
	}
	releases := make(map[string]core.Release)
	remember := func(rel core.Release) {
		if rel.ID != "" {
			releases[rel.ID] = rel
		}
	}
	searchKey := searchWriteKey(searchRequestFor(t))
	s.mu.RLock()
	for _, entry := range s.searchCache {
		if searchWriteKey(entry.req) == searchKey {
			for _, rel := range entry.results {
				remember(rel)
			}
		}
	}
	for key, pick := range s.recentWarmPicks {
		if key.title == t.Key {
			remember(pick.release)
		}
	}
	s.mu.RUnlock()

	s.con.mu.Lock()
	for _, recent := range s.con.recent {
		if recent.titleKey == t.Key {
			remember(recent.rel)
		}
	}
	remember(s.con.pins[t.Key].Release)
	var viewers []int64
	for key, choice := range s.con.viewerChoices {
		if key.key == t.Key {
			viewers = append(viewers, key.userID)
			remember(choice.Release)
		}
	}
	for _, record := range s.con.history {
		if record.TitleKey == t.Key && record.ReleaseID != "" && releases[record.ReleaseID].ID == "" {
			remember(core.Release{ID: record.ReleaseID})
		}
	}
	s.con.mu.Unlock()

	keys := make(map[string]struct{})
	// Stored content links identify the previous copy and its verification
	// aliases even after the process-local search and warm caches are gone.
	if s.db != nil {
		cutoff := s.now().Add(-max(s.healthTTL, maxQuickRecheckRetention)).Unix()
		rows, err := s.db.QueryContext(ctx, `
SELECT DISTINCT h.release_id, COALESCE(l.content_id, ''), COALESCE(l.prefetch_id, '')
FROM resolver_history h LEFT JOIN resolver_content_links l ON l.release_id=h.release_id
WHERE h.rating_key=? AND h.release_id<>'' AND h.resolved_at>=? AND h.background=0`, int64(t.Key), cutoff)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, content, prefetch string
			if err := rows.Scan(&id, &content, &prefetch); err != nil {
				rows.Close()
				return err
			}
			for _, key := range []string{id, content, storedUploadID(prefetch)} {
				if key != "" {
					keys[key] = struct{}{}
				}
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	for _, rel := range releases {
		urlKey, nzbHash, contentID := s.usenetVerdictKeys(rel, nil)
		s.usenetVerdicts.forgetAvailable(urlKey, nzbHash, contentID)
		for _, key := range s.allVerificationKeys(rel) {
			keys[key] = struct{}{}
		}
	}
	err := s.forgetSlowPlaybackSources(ctx, t.Key, releases)
	forgotAt := s.now()
	for key := range keys {
		s.noteForgotPlayback(key, forgotAt)
	}
	for key := range keys {
		s.usenetVerdicts.forgetAvailable(unscopedNZBContentID(key))
		err = errors.Join(err, s.forgetVerified(ctx, key))
		s.notify(fmt.Sprintf("forget-pass:%d:%s", forgotAt.UnixNano(), key))
	}
	_, pinErr := s.Unpin(ctx, t.Key)
	err = errors.Join(err, pinErr)
	for _, viewer := range viewers {
		_, choiceErr := s.ClearViewerChoice(ctx, viewer, t, "title")
		err = errors.Join(err, choiceErr)
	}
	s.invalidateVersionPrechecks(t.Key)
	return errors.Join(err, s.Forget(ctx, t))
}

func (s *Service) forgetAvailability(ctx context.Context, key core.RatingKey) error {
	s.availPersistMu.Lock()
	defer s.availPersistMu.Unlock()
	s.mu.Lock()
	s.forgetAvailabilityEpochLocked(int64(key))
	delete(s.avail, int64(key))
	s.mu.Unlock()
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM resolver_availability WHERE rating_key=?`, int64(key)); err != nil {
			return err
		}
	}
	s.notify("avail:" + key.String())
	return nil
}

// likePattern escapes a substring for LIKE ... ESCAPE '\' and lowercases
// it; callers compare against LOWER(column) (LIKE's case sensitivity
// differs between SQLite and PostgreSQL).
func likePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(strings.ToLower(q)) + "%"
}
