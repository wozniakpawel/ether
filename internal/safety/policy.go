// Package safety persists owner policy and enforces it at Plex request boundaries.
package safety

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	_ "time/tzdata" // Owner time policies work on hosts without a zoneinfo database.
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

func init() {
	store.Register("safety", 1, `CREATE TABLE safety_policies(user_id INTEGER PRIMARY KEY, policy TEXT NOT NULL);`)
}

// Policy is the owner's per-viewer content and playback policy. A viewer's
// stream limit and content rating limit are not here: they live on the user
// record (core.User.StreamLimit, core.User.MaxContentRating), which every
// protocol already reads.
type Policy struct {
	Bedtime         *core.Bedtime `json:"bedtime,omitempty"`
	BlockedGenres   []string      `json:"blockedGenres"`
	BlockedKeywords []string      `json:"blockedKeywords"`
	// AllowedTags shows this viewer only titles carrying at least one of
	// these owner tags; ExcludedTags hides every title carrying any of them.
	// An episode or season reads its show's tags. Matching ignores case;
	// an empty list is off. They narrow what the viewer may see and never
	// widen it: the rating limit on the user record still applies on top.
	AllowedTags    []string `json:"allowedTags,omitempty"`
	ExcludedTags   []string `json:"excludedTags,omitempty"`
	RemoteDisabled bool     `json:"remoteDisabled"`
	MaxBitrateKbps int      `json:"maxBitrateKbps"`
	// VideoTranscodingDisabled plays this viewer's video only as it is
	// (direct play or remux); the server-wide switch still applies when set.
	VideoTranscodingDisabled bool `json:"videoTranscodingDisabled,omitempty"`
	// DownloadTranscodingDisabled is the same rule for offline downloads only:
	// a download is made from a release that needs no video re-encode, or not
	// at all. It is independent of VideoTranscodingDisabled.
	DownloadTranscodingDisabled bool `json:"downloadTranscodingDisabled,omitempty"`
	// This viewer's download limit. DownloadLimitUnit is "" to follow the
	// server default, "none" for no limit, "titles" or "gb";
	// DownloadLimitPeriod is "day" (default) or "month".
	DownloadLimitUnit   string `json:"downloadLimitUnit,omitempty"`
	DownloadLimitAmount int    `json:"downloadLimitAmount,omitempty"`
	DownloadLimitPeriod string `json:"downloadLimitPeriod,omitempty"`
	// DownloadMaxHeight caps this viewer's download resolution below the
	// server's cap. 0 follows the server.
	DownloadMaxHeight int `json:"downloadMaxHeight,omitempty"`
	// AllowedHours is empty for any time, otherwise hours 0..23 in Timezone.
	AllowedHours []int  `json:"allowedHours"`
	Timezone     string `json:"timezone"`
	// AllowDownloads is an owner override of plex.tv allowSync. Nil means
	// the plex.tv default (and the server AllowFriends setting) still apply.
	AllowDownloads     *bool `json:"allowDownloads,omitempty"`
	AllowReleaseChoice *bool `json:"allowReleaseChoice,omitempty"`

	// Daily watch time in minutes, counted from real playback on the
	// server clock in the policy time zone (PolicyLocation). The weekend
	// days are Weekend's; every other day is a school day. 0 is no limit.
	DailyMinutesSchoolDay int `json:"dailyMinutesSchoolDay,omitempty"`
	DailyMinutesWeekend   int `json:"dailyMinutesWeekend,omitempty"`
	// Weekend is the viewer's weekend: core.WeekendSatSun (the default,
	// also for "") or core.WeekendFriSat. It picks the daily limit's
	// weekend days and bedtime's weekend nights (the nights before them).
	Weekend string `json:"weekend,omitempty"`
	// EpisodesInARow caps the items (episodes, and a movie as one item)
	// started in one sitting; a sitting ends after SittingGap without
	// playback. 0 is off.
	EpisodesInARow int `json:"episodesInARow,omitempty"`
	// StopAtBedtime ends what is playing when bedtime (or a closed allowed
	// hour) starts, instead of letting the current item finish.
	StopAtBedtime bool `json:"stopAtBedtime,omitempty"`
	// LimitWarnings are opt-in messages sent before a limit stops playback.
	LimitWarnings    []LimitWarning `json:"limitWarnings,omitempty"`
	LimitWarningsOff bool           `json:"limitWarningsOff,omitempty"`
	// LimitStopMessage replaces the default text shown when the daily
	// watch time stops a stream; BedtimeStopMessage when bedtime does. They
	// take the same placeholders as a warning.
	LimitStopMessage   string `json:"limitStopMessage,omitempty"`
	BedtimeStopMessage string `json:"bedtimeStopMessage,omitempty"`
	// PausedStopMinutes stops a stream left paused this long. 0 is off.
	PausedStopMinutes int  `json:"pausedStopMinutes,omitempty"`
	KidProfile        bool `json:"kidProfile,omitempty"`
	// KidsAge selects the defaults for a kid profile.
	KidsAge string `json:"kidsAge,omitempty"`
	// ContentGuideEnabled is independent of the Kids account and age-rating
	// switches. Category thresholds may be prefilled from KidsAge while this
	// remains off.
	ContentGuideEnabled bool              `json:"contentGuideEnabled,omitempty"`
	ContentGuideMax     map[string]string `json:"contentGuideMax,omitempty"`
	// ContentGuideUnknown is "allow" or "block" when no cached guide exists.
	// Empty means allow, so enabling a filter never blocks unknown titles by
	// surprise.
	ContentGuideUnknown string `json:"contentGuideUnknown,omitempty"`
}

// LimitWarning is one warning before a limit stops playback: Minutes before
// the stop, with Text (empty uses the default text for the limit).
// Placeholders: {minutes}, {limit} and {time}.
type LimitWarning struct {
	Minutes int    `json:"minutes"`
	Text    string `json:"text,omitempty"`
}

type OwnerTagSource interface {
	OwnerTagsOf(key, showKey core.RatingKey) ([]string, bool)
}

type Service struct {
	ownerTags             OwnerTagSource
	pluginAncestors       PluginAncestors
	ownerCollectionLabels bool
	catalogBrowseAllowed  func(context.Context, *core.User, *core.Title) bool
	catalogAllowed        func(context.Context, *core.User, *core.Title) bool // installed once before request serving
	// catalogEvidence reads the stored facts catalogAllowed and
	// catalogBrowseAllowed check, for a batch of titles at once.
	catalogEvidence func(context.Context, *core.User, []core.Title) context.Context
	db              *sql.DB
	policyWriteMu   sync.Mutex
	mu              sync.RWMutex
	policies        map[int64]Policy

	invalMu sync.Mutex
	inval   *clusterbus.Invalidator // nil on a standalone server
	gen     atomic.Uint64

	plexShare        func(*core.User) PlexShare
	friendsDownloads func() bool
	downloadDefaults func() core.DownloadAllowance
	downloadMu       sync.Mutex
	now              func() time.Time
	shareCache       map[int64]cachedShare

	playbackMu    sync.Mutex
	playbackEpoch map[int64]playbackConfirm

	onPut atomic.Pointer[func(int64, Policy)]
}

// SetOnPut installs an optional non-blocking observer notified when a viewer's
// safety policy is saved.
func (s *Service) SetOnPut(fn func(viewerID int64, p Policy)) {
	if s == nil {
		return
	}
	if fn == nil {
		s.onPut.Store(nil)
		return
	}
	s.onPut.Store(&fn)
}

// Generation changes when a viewer's safety policy is saved.
func (s *Service) Generation() uint64 {
	if s == nil {
		return 0
	}
	return s.gen.Load()
}

// playbackConfirm is an unrestricted viewer's fenced snapshot at one epoch.
// A later play re-reads the epoch and skips the write when it has not moved.
type playbackConfirm struct {
	epoch  int64
	user   core.User
	policy Policy
}

func New(ctx context.Context, db *sql.DB) (*Service, error) {
	ownerCollectionLabels, err := sharefilter.OwnerCollectionsAvailable(ctx, db)
	if err != nil {
		return nil, err
	}
	s := &Service{db: db, policies: map[int64]Policy{}, ownerCollectionLabels: ownerCollectionLabels}
	if err := s.reload(ctx); err != nil {
		return nil, err
	}
	if err := s.applyViewerTagsEnv(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// reload replaces the cached policies with the stored ones.
func (s *Service) reload(ctx context.Context) error {
	s.policyWriteMu.Lock()
	defer s.policyWriteMu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT user_id,policy FROM safety_policies`)
	if err != nil {
		return err
	}
	defer rows.Close()
	policies := map[int64]Policy{}
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		var p Policy
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return err
		}
		policies[id] = p
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if !reflect.DeepEqual(s.policies, policies) {
		s.policies = policies
		s.gen.Add(1)
	}
	s.mu.Unlock()
	return nil
}

// Refresh reloads cached safety policies after direct database updates.
func (s *Service) Refresh(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if err := s.reload(ctx); err != nil {
		return err
	}
	s.invalMu.Lock()
	iv := s.inval
	s.invalMu.Unlock()
	iv.Notify("")
	return nil
}

// SetBus connects the cluster bus (nil disconnects): policy changes made on
// this node reach the others' caches and vice versa.
func (s *Service) SetBus(bus clusterbus.Bus) {
	iv := clusterbus.NewInvalidator(bus, "safety", nil, func(ctx context.Context, _ []string, _ bool) {
		_ = s.reload(ctx) // on error keep the last policies; the next change retries
	})
	s.invalMu.Lock()
	old := s.inval
	s.inval = iv
	s.invalMu.Unlock()
	old.Close()
}

// Close disconnects the cluster bus.
func (s *Service) Close() { s.SetBus(nil) }
func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (s *Service) Get(id int64) Policy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.policies[id]
	p.AllowDownloads = cloneBoolPtr(p.AllowDownloads)
	p.AllowReleaseChoice = cloneBoolPtr(p.AllowReleaseChoice)
	p.Bedtime = cloneBedtime(p.Bedtime)
	p.AllowedHours = append([]int(nil), p.AllowedHours...)
	p.BlockedGenres = append([]string(nil), p.BlockedGenres...)
	p.BlockedKeywords = append([]string(nil), p.BlockedKeywords...)
	p.AllowedTags = append([]string(nil), p.AllowedTags...)
	p.ExcludedTags = append([]string(nil), p.ExcludedTags...)
	p.LimitWarnings = append([]LimitWarning(nil), p.LimitWarnings...)
	p.ContentGuideMax = cloneGuideLimits(p.ContentGuideMax)
	return p
}

// All returns a cloned snapshot of every stored viewer policy.
func (s *Service) All() map[int64]Policy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[int64]Policy, len(s.policies))
	for id, p := range s.policies {
		p.AllowDownloads = cloneBoolPtr(p.AllowDownloads)
		p.AllowReleaseChoice = cloneBoolPtr(p.AllowReleaseChoice)
		p.Bedtime = cloneBedtime(p.Bedtime)
		p.AllowedHours = append([]int(nil), p.AllowedHours...)
		p.BlockedGenres = append([]string(nil), p.BlockedGenres...)
		p.BlockedKeywords = append([]string(nil), p.BlockedKeywords...)
		p.AllowedTags = append([]string(nil), p.AllowedTags...)
		p.ExcludedTags = append([]string(nil), p.ExcludedTags...)
		p.LimitWarnings = append([]LimitWarning(nil), p.LimitWarnings...)
		p.ContentGuideMax = cloneGuideLimits(p.ContentGuideMax)
		out[id] = p
	}
	return out
}

// Validate reports why p cannot be stored, if it cannot.
func (p Policy) Validate() error {
	if err := validateBedtime(p.Bedtime); err != nil {
		return err
	}
	if p.MaxBitrateKbps < 0 {
		return fmt.Errorf("invalid viewer or bitrate")
	}
	switch p.DownloadLimitUnit {
	case "", "none", "titles", "gb":
	default:
		return fmt.Errorf("download limit unit must be titles or gb")
	}
	if p.DownloadLimitPeriod != "" && p.DownloadLimitPeriod != "day" && p.DownloadLimitPeriod != "month" {
		return fmt.Errorf("download limit period must be day or month")
	}
	if p.DownloadLimitAmount < 0 || p.DownloadLimitAmount > 100000 || p.DownloadMaxHeight < 0 {
		return fmt.Errorf("invalid download limit")
	}
	for _, h := range p.AllowedHours {
		if h < 0 || h > 23 {
			return fmt.Errorf("hours must be 0..23")
		}
	}
	if p.Timezone != "" {
		if _, err := time.LoadLocation(p.Timezone); err != nil {
			return fmt.Errorf("invalid timezone")
		}
	}
	if err := p.validateTimeLimits(); err != nil {
		return err
	}
	if p.ContentGuideUnknown != "" && p.ContentGuideUnknown != GuideUnknownAllow && p.ContentGuideUnknown != GuideUnknownBlock {
		return fmt.Errorf("unknown guide behavior must be allow or block")
	}
	if !validGuideLimits(p.ContentGuideMax) {
		return fmt.Errorf("invalid content guide category or severity")
	}
	for _, tags := range [][]string{p.AllowedTags, p.ExcludedTags} {
		if len(tags) > maxPolicyTags {
			return fmt.Errorf("use at most %d tags", maxPolicyTags)
		}
		for _, tag := range tags {
			if strings.TrimSpace(tag) == "" || strings.ContainsRune(tag, 0) || utf8.RuneCountInString(strings.TrimSpace(tag)) > 64 {
				return fmt.Errorf("each tag must contain between 1 and 64 characters")
			}
		}
	}
	return nil
}

// maxPolicyTags bounds each of a viewer's tag lists.
const maxPolicyTags = 32

// normalizePolicyTags folds tags the way owner tags are stored (trimmed,
// lower-case) and drops duplicates. Blank entries are kept for Validate.
func normalizePolicyTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		tag = strings.ToLower(strings.TrimSpace(tag))
		if !seen[tag] {
			seen[tag] = true
			out = append(out, tag)
		}
	}
	return out
}

// SetOwnerTags installs the owner tag source during construction.
func (s *Service) SetOwnerTags(src OwnerTagSource) {
	s.ownerTags = src
}

// PluginAncestors reports which plugin titles stand below one, a show for its
// episodes, that carries one of the genres.
type PluginAncestors func(context.Context, []core.RatingKey, []string) (map[core.RatingKey]bool, error)

func (s *Service) SetPluginAncestors(src PluginAncestors) { s.pluginAncestors = src }

// OwnerTags is the installed owner tag source, nil when there is none.
func (s *Service) OwnerTags() OwnerTagSource {
	if s == nil {
		return nil
	}
	return s.ownerTags
}

func (s *Service) Put(ctx context.Context, id int64, p Policy) error {
	return s.writePolicy(ctx, id, p, nil)
}

// Patch applies an authorized field edit to the current durable policy. It
// serializes with full policy replacements, including writes on other nodes.
func (s *Service) Patch(ctx context.Context, id int64, edit func(*Policy) error) error {
	return s.writePolicy(ctx, id, Policy{}, edit)
}

func (s *Service) writePolicy(ctx context.Context, id int64, p Policy, edit func(*Policy) error) error {
	if id <= 0 {
		return fmt.Errorf("invalid viewer or bitrate")
	}
	s.policyWriteMu.Lock()
	defer s.policyWriteMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if edit != nil {
		// Reserve the writer before a SQLite read. PostgreSQL additionally
		// locks an existing row while the edit reads and changes it.
		if _, err := tx.ExecContext(ctx, `INSERT INTO safety_policies(user_id,policy) VALUES(?,'{}') ON CONFLICT(user_id) DO NOTHING`, id); err != nil {
			return err
		}
		query := `SELECT policy FROM safety_policies WHERE user_id=?`
		if store.DialectOf(s.db) == store.Postgres {
			query += ` FOR UPDATE`
		}
		var raw string
		if err := tx.QueryRowContext(ctx, query, id).Scan(&raw); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return err
		}
		if err := edit(&p); err != nil {
			return err
		}
	}
	// Cache an independent snapshot, just as Get returns one to callers.
	p.AllowDownloads = cloneBoolPtr(p.AllowDownloads)
	p.AllowReleaseChoice = cloneBoolPtr(p.AllowReleaseChoice)
	p.Bedtime = cloneBedtime(p.Bedtime)
	p.AllowedHours = append([]int(nil), p.AllowedHours...)
	p.BlockedGenres = append([]string(nil), p.BlockedGenres...)
	p.BlockedKeywords = append([]string(nil), p.BlockedKeywords...)
	p.AllowedTags = normalizePolicyTags(p.AllowedTags)
	p.ExcludedTags = normalizePolicyTags(p.ExcludedTags)
	p.LimitWarnings = normalizeLimitWarnings(p.LimitWarnings)
	p.ContentGuideMax = cloneGuideLimits(p.ContentGuideMax)
	p.LimitStopMessage = strings.TrimSpace(p.LimitStopMessage)
	p.BedtimeStopMessage = strings.TrimSpace(p.BedtimeStopMessage)
	if p.Bedtime != nil {
		// The weekend lives on the policy, not on the bedtime.
		p.Bedtime.Weekend = ""
		if p.Bedtime.WakeTime == "" {
			p.Bedtime.WakeTime = "06:00"
		}
		if p.Bedtime.Timezone != "" {
			p.Timezone = p.Bedtime.Timezone
		} else {
			p.Bedtime.Timezone = p.Timezone
		}
		p.AllowedHours = nil
	}
	if err := p.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO safety_policies(user_id,policy) VALUES(?,?) ON CONFLICT(user_id) DO UPDATE SET policy=excluded.policy`, id, string(raw)); err != nil {
		return err
	}
	if err = viewerpolicy.AddInputs(ctx, s.db, tx, viewerpolicy.SourceSafety, PolicyInputs(p)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	s.policies[id] = p
	s.gen.Add(1)
	s.mu.Unlock()
	s.invalMu.Lock()
	iv := s.inval
	s.invalMu.Unlock()
	iv.Notify(strconv.FormatInt(id, 10))
	if fn := s.onPut.Load(); fn != nil && *fn != nil {
		(*fn)(id, p)
	}
	return nil
}

// PolicyInputs lists the catalogue facts p reads. An episode inherits its
// show's keywords while it has none of its own, so the set's emptiness
// counts as well as each blocked value (Inputs.Field records both).
func PolicyInputs(p Policy) viewerpolicy.Inputs {
	in := viewerpolicy.Inputs{}
	if len(p.BlockedGenres) > 0 {
		in.Field("genre", p.BlockedGenres...)
	}
	if len(p.BlockedKeywords) > 0 {
		in.Field("keyword", p.BlockedKeywords...)
	}
	if len(p.AllowedTags) > 0 || len(p.ExcludedTags) > 0 {
		in.Field("tag")
	}
	return in
}

// ReadPolicyInputs is the safety source of a viewer-policy inputs rebuild.
func ReadPolicyInputs(ctx context.Context, tx *sql.Tx) (viewerpolicy.Inputs, error) {
	rows, err := tx.QueryContext(ctx, `SELECT policy FROM safety_policies`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	in := viewerpolicy.Inputs{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var p Policy
		if json.Unmarshal([]byte(raw), &p) != nil {
			// Unreadable: whatever it blocks, treat both facets as read.
			in.Field("genre", "\x00")
			in.Field("keyword", "\x00")
			in.Field("tag")
			continue
		}
		for k := range PolicyInputs(p) {
			in[k] = struct{}{}
		}
	}
	return in, rows.Err()
}

// SetCatalogPolicy installs viewer-aware direct and discovery catalogue policies during construction.
func (s *Service) SetCatalogPolicy(direct, browse func(*core.User, *core.Title) bool) {
	wrap := func(check func(*core.User, *core.Title) bool) func(context.Context, *core.User, *core.Title) bool {
		if check == nil {
			return nil
		}
		return func(_ context.Context, u *core.User, t *core.Title) bool { return check(u, t) }
	}
	s.SetContextCatalogPolicy(wrap(direct), wrap(browse), nil)
}

// SetContextCatalogPolicy installs catalogue checks that can share batch
// evidence, and evidence, which reads that evidence for a batch of titles.
func (s *Service) SetContextCatalogPolicy(direct, browse func(context.Context, *core.User, *core.Title) bool, evidence func(context.Context, *core.User, []core.Title) context.Context) {
	s.catalogAllowed = direct
	s.catalogBrowseAllowed = browse
	s.catalogEvidence = evidence
}

// PrepareVisibilityEvidence reads, once for the batch, everything Allowed,
// PolicyAllowedContext and the catalogue checks read of these titles: owner
// tags, share-label decisions and the catalogue's stored visibility facts.
// A check of one of them on the returned context then reads nothing.
func (s *Service) PrepareVisibilityEvidence(ctx context.Context, u *core.User, titles []core.Title) context.Context {
	ctx = s.PrepareTitlePolicy(ctx, u, titles)
	if s.catalogEvidence != nil && len(titles) != 0 {
		ctx = s.catalogEvidence(ctx, u, titles)
	}
	return ctx
}

// TitleFacts is what Allowed reads of a title beyond its row for u: the
// genres and keywords u's policy blocks. Ratings and collections are on the
// row. The catalogue policy installed by SetCatalogPolicy is the
// catalogue's to state (core.SearchCandidates).
func (s *Service) TitleFacts(u *core.User) core.TitleFacts {
	if u == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.policies[u.ID]
	var facts core.TitleFacts
	if len(p.BlockedGenres) > 0 {
		facts |= core.FactGenres
	}
	if len(p.BlockedKeywords) > 0 {
		facts |= core.FactKeywords
	}
	return facts
}

func (s *Service) Allowed(u *core.User, t *core.Title) bool {
	return s.ScheduledAllowedInContext(context.Background(), u, t)
}

// AllowedInContext is Allowed on the caller's context, so a check reads
// the batch evidence prepared on it (PrepareVisibilityEvidence) and runs
// within the request. frontend.TitleAllowedContext prefers it to Allowed.
func (s *Service) AllowedInContext(ctx context.Context, u *core.User, t *core.Title) bool {
	return s.ScheduledAllowedInContext(ctx, u, t)
}

// ScheduledAllowedInContext applies the direct catalogue and safety policy using prepared evidence.
func (s *Service) ScheduledAllowedInContext(ctx context.Context, u *core.User, t *core.Title) bool {
	if s.catalogAllowed != nil && !s.catalogAllowed(ctx, u, t) {
		return false
	}
	return s.PolicyAllowedContext(ctx, u, t)
}

// SetMaxRating is a no-op denial on a standalone safety service; host-side
// rating mutation is authorized and persisted through the app's ViewerPolicy.
func (s *Service) SetMaxRating(context.Context, *core.User, string) error {
	return core.ErrUnauthorized
}

// PolicyAllowedContext evaluates mandatory safety and share restrictions
// for u without consulting catalogue visibility rules, on the caller's
// context.
func (s *Service) PolicyAllowedContext(ctx context.Context, u *core.User, t *core.Title) bool {
	if t == nil || t.Adult {
		return false
	}
	if u == nil {
		return true
	}
	batch, _ := ctx.Value(titlePolicyBatchKey{s}).(titlePolicyBatch)
	tags := s.ownerTags
	if batch.of(u) && batch.tags != nil {
		tags = batch.tags
	}
	policy := s.ForUser(u)
	if !AllowedWithPolicyTags(u, t, policy, tags) || batch.of(u) && batch.facts.blocks(t) {
		return false
	}
	if t.Key.IsPluginKey() && len(policy.BlockedGenres) > 0 && s.pluginAncestors != nil &&
		(!batch.of(u) || !batch.facts.covers([]core.Title{*t}, policy)) && s.readPolicyFacts(ctx, policy, []core.Title{*t}).blocks(t) {
		return false // the genre stands on the show above this episode
	}
	compiled := shareFilterFor(t, s.compiledFor(u))
	if ownerSetsRating(u) {
		compiled.allowRatings = nil
		compiled.denyRatings = nil
		compiled.maxRating = ""
		compiled.minRating = ""
	}
	if batch.of(u) {
		if value, ok := batch.shareLabel(t, compiled); ok {
			enf := contentrating.EffectiveEnforcement(t.EnforcementRating, t.ContentRating, t.Adult, t.Keywords)
			return value && ratingCompiledPasses(t.ContentRating, enf, compiled)
		}
	}
	return s.sharePassesCompiled(ctx, t, compiled)
}

// RestrictsTitles reports whether PolicyAllowed can hide from u a title it
// shows an unrestricted viewer: a rating limit, blocked genres or keywords,
// owner-tag lists, or a share filter on ratings or labels.
func (s *Service) RestrictsTitles(u *core.User) bool {
	if u == nil {
		return true
	}
	if strings.TrimSpace(u.MaxContentRating) != "" {
		return true
	}
	p := s.ForUser(u)
	if len(p.BlockedGenres) > 0 || len(p.BlockedKeywords) > 0 || len(p.AllowedTags) > 0 || len(p.ExcludedTags) > 0 {
		return true
	}
	share := s.compiledFor(u)
	for _, f := range []compiledFilter{share.movies, share.tv} {
		if f.hasRatingRestriction() || len(f.allowLabels) > 0 || len(f.denyLabels) > 0 {
			return true
		}
	}
	return false
}

// AllowedWithPolicy evaluates caller-owned policy facts. The caller must
// separately enforce the catalog visibility gate and durable policy fence.
func AllowedWithPolicy(u *core.User, t *core.Title, p Policy) bool {
	return AllowedWithPolicyTags(u, t, p, nil)
}

func AllowedWithPolicyTags(u *core.User, t *core.Title, p Policy, tags OwnerTagSource) bool {
	if t == nil || t.Adult {
		return false
	}
	if u == nil {
		return true
	}
	enf := contentrating.EffectiveEnforcement(t.EnforcementRating, t.ContentRating, t.Adult, t.Keywords)
	if contentrating.EnforceExceeds(enf, u.MaxContentRating) {
		return false
	}
	return !blockedValue(t.Genres, p.BlockedGenres) && !blockedValue(t.Keywords, p.BlockedKeywords) && TagsAllowed(t, p, tags)
}

func blockedValue(values, bans []string) bool {
	for _, v := range values {
		for _, b := range bans {
			if strings.EqualFold(strings.TrimSpace(v), strings.TrimSpace(b)) {
				return true
			}
		}
	}
	return false
}

// TagsAllowed applies p's owner-tag lists to t: ExcludedTags hides a title
// carrying any of them, AllowedTags hides a title carrying none of them. An
// episode or season reads its show's tags as well as its own. Without a
// readable tag source a policy with tag lists refuses.
func TagsAllowed(t *core.Title, p Policy, tags OwnerTagSource) bool {
	if len(p.AllowedTags) == 0 && len(p.ExcludedTags) == 0 {
		return true
	}
	if t == nil || t.Key == 0 || tags == nil {
		return false
	}
	owned, ok := tags.OwnerTagsOf(t.Key, t.ShowKey)
	if !ok {
		return false
	}
	if hasAnyTag(owned, p.ExcludedTags) {
		return false
	}
	return len(p.AllowedTags) == 0 || hasAnyTag(owned, p.AllowedTags)
}

func hasAnyTag(have, want []string) bool {
	for _, h := range have {
		h = strings.TrimSpace(h)
		for _, w := range want {
			if w = strings.ToLower(strings.TrimSpace(w)); w != "" && h == w {
				return true
			}
		}
	}
	return false
}

func (s *Service) CanPlay(u *core.User, remote bool, now time.Time) bool {
	return CanPlayWithPolicy(u, s.ForUser(u), remote, now)
}

// CanPlayWithPolicy checks restrictions that also apply to a running item.
// Time windows are checked only by ConfirmAdmission, so an item can finish.
func CanPlayWithPolicy(u *core.User, p Policy, remote bool, now time.Time) bool {
	if u == nil {
		return false
	}
	if remote && p.RemoteDisabled {
		return false
	}
	return true
}

// PolicyInTx reads the durable policy row. A missing row is unrestricted.
func (s *Service) PolicyInTx(ctx context.Context, tx *sql.Tx, viewerID int64) (Policy, error) {
	if s == nil || tx == nil || viewerID <= 0 {
		return Policy{}, fmt.Errorf("safety: invalid viewer")
	}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT policy FROM safety_policies WHERE user_id=?`, viewerID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Policy{}, nil
	}
	if err != nil {
		return Policy{}, err
	}
	var policy Policy
	if err := json.Unmarshal([]byte(raw), &policy); err != nil {
		return Policy{}, err
	}
	if err := policy.Validate(); err != nil {
		return Policy{}, err
	}
	return policy, nil
}

// Preset is a parental-controls starting point. MaxContentRating belongs on
// the viewer's user record; Policy is stored here. JSON flattens both.
type Preset struct {
	MaxContentRating string `json:"maxContentRating"`
	Policy
}

func KidsPreset(age string) Preset {
	rating := "PG"
	bedtime := "20:00"
	switch age {
	case "preschool":
		rating = "TV-Y"
		bedtime = "19:00"
	case "teens":
		rating = "PG-13"
		bedtime = "22:00"
	}
	return Preset{MaxContentRating: rating, Policy: Policy{Bedtime: &core.Bedtime{Time: bedtime, WakeTime: "06:00"}, BlockedKeywords: []string{"pornography", "erotic movie"}}}
}
func (s *Service) Handler() http.Handler {
	m := &route.Mux{}
	m.HandleFunc("GET /{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			http.Error(w, "invalid viewer", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.Get(id))
	})
	m.HandleFunc("PUT /{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		var p Policy
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		d.DisallowUnknownFields()
		if id <= 0 {
			http.Error(w, "invalid viewer", 400)
			return
		}
		if err := d.Decode(&p); err != nil {
			http.Error(w, "invalid policy", 400)
			return
		}
		if err := s.Put(r.Context(), id, p); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p)
	})
	m.HandleFunc("GET /presets/kids", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(KidsPreset(r.URL.Query().Get("age")))
	})
	return m
}

// BrowseBlocks is the part of a viewer's policy that library SQL can apply
// before pagination: blocked genres and blocked keywords. The rating limit
// is on the user record, which browse filters already read.
func (s *Service) BrowseBlocks(u *core.User) (genres, keywords []string) {
	if s == nil || u == nil {
		return nil, nil
	}
	p := s.ForUser(u)
	return append([]string(nil), p.BlockedGenres...), append([]string(nil), p.BlockedKeywords...)
}

// BrowseShareFilter is the parsed plex.tv share predicate for one library
// type, ready to push into catalog SQL. Owner rating caps drop plex.tv
// rating clauses and keep label clauses.
func (s *Service) BrowseShareFilter(u *core.User, typ core.MediaType) core.Filter {
	if s == nil || u == nil {
		return core.Filter{}
	}
	c := s.compiledFor(u)
	f := c.movies
	if typ == core.TypeShow || typ == core.TypeSeason || typ == core.TypeEpisode {
		f = c.tv
	}
	out := f.forType(typ, ownerSetsRating(u))
	// The viewer's own tag lists travel with the share predicate, so every
	// browse that pushes the share into SQL applies them before paging.
	p := s.ForUser(u)
	out.RequireViewerTags = p.AllowedTags
	out.ExcludeTags = append(out.ExcludeTags, p.ExcludedTags...)
	return out
}

// ForUser is u's policy.
func (s *Service) ForUser(u *core.User) Policy {
	if u == nil {
		return Policy{}
	}
	return s.Get(u.ID)
}

// UserPolicy implements core.UserPolicySource: the viewer as policy-aware
// code should see them. The stream and rating limits are already on the user
// record, so this is an independent copy callers may modify.
func (s *Service) UserPolicy(u *core.User) *core.User {
	if u == nil {
		return nil
	}
	out := *u
	out.AllowedLibraries = append([]core.LibraryID(nil), u.AllowedLibraries...)
	return &out
}
func (s *Service) BitrateLimit(u *core.User) int { return s.ForUser(u).MaxBitrateKbps }

// DownloadTranscodingDisabled reports whether u's downloads must not
// re-encode video: the server default or the owner's switch for u.
func (s *Service) DownloadTranscodingDisabled(u *core.User) bool {
	return s.DownloadAllowance(u).NoTranscode
}

// VideoTranscodingDisabled reports the owner's per-viewer switch.
func (s *Service) VideoTranscodingDisabled(u *core.User) bool {
	return u != nil && s.ForUser(u).VideoTranscodingDisabled
}

// CanChooseRelease defaults to adults without viewing restrictions.
func (s *Service) CanChooseRelease(u *core.User) bool {
	if u == nil || u.ID <= 0 {
		return false
	}
	if override := s.Get(u.ID).AllowReleaseChoice; override != nil {
		return *override
	}
	return u.IsOwner || (!u.PlexRestricted && !s.Restricted(u))
}

func (s *Service) Restricted(u *core.User) bool {
	if u == nil {
		return true
	}
	p := s.ForUser(u)
	share := s.shareFor(u)
	return p.Bedtime != nil || len(p.AllowedHours) > 0 || u.MaxContentRating != "" || len(u.AllowedLibraries) > 0 || len(p.BlockedGenres) > 0 || len(p.BlockedKeywords) > 0 ||
		len(p.AllowedTags) > 0 || len(p.ExcludedTags) > 0 || p.HasWatchLimits() || p.ContentGuideEnabled ||
		share.FilterMovies != "" || share.FilterTelevision != ""
}

// DiscoveryAllowed adds browsing preferences without weakening content safety.
func (s *Service) DiscoveryAllowed(u *core.User, t *core.Title) bool {
	return s.DiscoveryAllowedContext(context.Background(), u, t)
}

func (s *Service) DiscoveryAllowedContext(ctx context.Context, u *core.User, t *core.Title) bool {
	return s.ScheduledAllowedInContext(ctx, u, t) && (s.catalogBrowseAllowed == nil || s.catalogBrowseAllowed(ctx, u, t))
}

// LabelSources reports which shared-label stores direct title policy checks.
func (s *Service) LabelSources() (ownerTags, ownerCollections bool) {
	return s.ownerTags != nil, s.ownerCollectionLabels
}
