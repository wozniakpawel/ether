package safety

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Daily watch time, bonus minutes and episodes in a row. Usage is counted
// from real playback by the limit enforcer (EnforceLimits) on the server
// clock, bucketed by local day in the policy time zone.

func init() {
	// safety_watch_days: seconds watched and bonus minutes granted for one
	// local day ("2006-01-02" in the policy time zone).
	// safety_watch_sittings: the viewer's current sitting, the items it
	// started in order, and when playback was last seen.
	// safety_limit_notices: warnings and stops already sent to a stream, so
	// a restart or another node does not send them again.
	store.Register("safety", 9, `
		CREATE TABLE safety_watch_days(user_id BIGINT NOT NULL, day TEXT NOT NULL, seconds BIGINT NOT NULL DEFAULT 0, bonus_minutes INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(user_id, day));
		CREATE TABLE safety_watch_sittings(user_id BIGINT PRIMARY KEY, started_at BIGINT NOT NULL, last_active BIGINT NOT NULL, items TEXT NOT NULL DEFAULT '[]');
		CREATE TABLE safety_limit_notices(session_id TEXT NOT NULL, notice TEXT NOT NULL, sent_at BIGINT NOT NULL, PRIMARY KEY(session_id, notice));
	`)
	store.RegisterViewerTable("safety", "safety_watch_days", "user_id", store.ViewerMergeDrop)
	store.RegisterViewerTable("safety", "safety_watch_sittings", "user_id", store.ViewerMergeDrop)
}

const (
	// SittingGap is how long without playback ends a sitting.
	SittingGap = 30 * time.Minute

	maxDailyMinutes   = 24 * 60
	maxEpisodesInARow = 50
	maxBonusMinutes   = 12 * 60
	maxLimitWarnings  = 5
	maxWarningMinutes = 120
	maxLimitText      = 300
	// maxPausedStopMinutes is the longest paused stop: a day.
	maxPausedStopMinutes = 24 * 60
)

// HasWatchLimits reports whether p limits daily watch time or items in a row.
func (p Policy) HasWatchLimits() bool {
	return p.KidProfile && (p.DailyMinutesSchoolDay > 0 || p.DailyMinutesWeekend > 0 || p.EpisodesInARow > 0)
}

func (p Policy) validateTimeLimits() error {
	for _, m := range []int{p.DailyMinutesSchoolDay, p.DailyMinutesWeekend} {
		if m < 0 || m > maxDailyMinutes {
			return fmt.Errorf("daily watch time must be between 0 and %d minutes", maxDailyMinutes)
		}
	}
	if p.EpisodesInARow < 0 || p.EpisodesInARow > maxEpisodesInARow {
		return fmt.Errorf("episodes in a row must be between 0 and %d", maxEpisodesInARow)
	}
	if len(p.LimitWarnings) > maxLimitWarnings {
		return fmt.Errorf("use at most %d warnings", maxLimitWarnings)
	}
	seen := map[int]bool{}
	for _, w := range p.LimitWarnings {
		if w.Minutes < 1 || w.Minutes > maxWarningMinutes {
			return fmt.Errorf("a warning must come 1 to %d minutes before the stop", maxWarningMinutes)
		}
		if seen[w.Minutes] {
			return fmt.Errorf("two warnings use %d minutes", w.Minutes)
		}
		seen[w.Minutes] = true
		if utf8.RuneCountInString(w.Text) > maxLimitText {
			return fmt.Errorf("a warning text must be at most %d characters", maxLimitText)
		}
	}
	if utf8.RuneCountInString(p.LimitStopMessage) > maxLimitText || utf8.RuneCountInString(p.BedtimeStopMessage) > maxLimitText {
		return fmt.Errorf("the stop message must be at most %d characters", maxLimitText)
	}
	if p.PausedStopMinutes < 0 || p.PausedStopMinutes > maxPausedStopMinutes {
		return fmt.Errorf("the paused stop must be between 0 and %d minutes", maxPausedStopMinutes)
	}
	if p.KidsAge != "" && !slices.Contains(KidsAgeGroups, p.KidsAge) {
		return fmt.Errorf("unknown kids age group")
	}
	if !core.ValidWeekend(p.Weekend) {
		return fmt.Errorf("weekend must be sat-sun or fri-sat")
	}
	return nil
}

// normalizeLimitWarnings trims texts and orders warnings from the earliest
// (most minutes) to the last.
func normalizeLimitWarnings(ws []LimitWarning) []LimitWarning {
	if len(ws) == 0 {
		return nil
	}
	out := make([]LimitWarning, 0, len(ws))
	for _, w := range ws {
		w.Text = strings.TrimSpace(w.Text)
		out = append(out, w)
	}
	slices.SortStableFunc(out, func(a, b LimitWarning) int { return b.Minutes - a.Minutes })
	return out
}

// warnings are p's effective warnings, earliest first.
func (p Policy) warnings() []LimitWarning {
	if p.LimitWarningsOff || len(p.LimitWarnings) == 0 {
		return nil
	}
	return normalizeLimitWarnings(p.LimitWarnings)
}

// PolicyLocation is the zone p's clock limits use: the bedtime zone, then
// the policy time zone, then the server's own zone.
func PolicyLocation(p Policy) *time.Location {
	if loc := PolicyZone(p); loc != nil {
		return loc
	}
	return time.Local
}

// PolicyZone is the zone set for the viewer, the bedtime's before the
// policy's, or nil when neither is set.
func PolicyZone(p Policy) *time.Location {
	zone := p.Timezone
	if p.Bedtime != nil && p.Bedtime.Timezone != "" {
		zone = p.Bedtime.Timezone
	}
	if zone != "" {
		if loc, err := time.LoadLocation(zone); err == nil {
			return loc
		}
	}
	return nil
}

func watchDay(at time.Time, loc *time.Location) string { return at.In(loc).Format("2006-01-02") }

// nextMidnight is the start of the local day after at's.
func nextMidnight(at time.Time, loc *time.Location) time.Time {
	l := at.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day()+1, 0, 0, 0, 0, loc)
}

// DailyLimitMinutes is p's watch time for the local day containing at, by
// the viewer's weekend (p.Weekend); 0 is no limit.
func DailyLimitMinutes(p Policy, at time.Time) int {
	if core.WeekendDay(at.In(PolicyLocation(p)).Weekday(), p.Weekend) {
		return p.DailyMinutesWeekend
	}
	return p.DailyMinutesSchoolDay
}

type daySpan struct {
	day string
	d   time.Duration
}

// splitByDay splits the playback interval [from, to) at local midnights.
func splitByDay(from, to time.Time, loc *time.Location) []daySpan {
	var out []daySpan
	for from.Before(to) {
		end := nextMidnight(from, loc)
		if end.After(to) {
			end = to
		}
		out = append(out, daySpan{day: watchDay(from, loc), d: end.Sub(from)})
		from = end
	}
	return out
}

// WatchStatus is a viewer's watch time today and current sitting.
type WatchStatus struct {
	Day      string    `json:"day"`
	Timezone string    `json:"timezone"`
	ResetsAt time.Time `json:"resetsAt"`
	// LimitMinutes is today's limit without bonus; 0 is no limit today.
	LimitMinutes int   `json:"limitMinutes"`
	BonusMinutes int   `json:"bonusMinutes"`
	UsedSeconds  int64 `json:"usedSeconds"`
	// LeftSeconds is the time left today with bonus; 0 when there is no
	// limit (see Limited).
	LeftSeconds int64 `json:"leftSeconds"`
	Limited     bool  `json:"limited"`
	Exhausted   bool  `json:"exhausted"`
	// EpisodesInARow is the cap and SittingItems the items started in the
	// current sitting. BreakUntil is when a reached cap clears.
	EpisodesInARow int        `json:"episodesInARow"`
	SittingItems   int        `json:"sittingItems"`
	InARowReached  bool       `json:"inARowReached"`
	BreakUntil     *time.Time `json:"breakUntil,omitempty"`

	items       []core.RatingKey
	sittingFrom time.Time
}

type sitting struct {
	startedAt, lastActive time.Time
	items                 []core.RatingKey
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readWatchDay(ctx context.Context, q rowQuerier, id int64, day string) (seconds int64, bonus int, err error) {
	err = q.QueryRowContext(ctx, `SELECT seconds, bonus_minutes FROM safety_watch_days WHERE user_id=? AND day=?`, id, day).Scan(&seconds, &bonus)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	return seconds, bonus, err
}

func readSitting(ctx context.Context, q rowQuerier, id int64) (sitting, bool, error) {
	var started, last int64
	var raw string
	err := q.QueryRowContext(ctx, `SELECT started_at, last_active, items FROM safety_watch_sittings WHERE user_id=?`, id).Scan(&started, &last, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return sitting{}, false, nil
	}
	if err != nil {
		return sitting{}, false, err
	}
	out := sitting{startedAt: time.Unix(started, 0).UTC(), lastActive: time.Unix(last, 0).UTC()}
	var keys []int64
	_ = json.Unmarshal([]byte(raw), &keys)
	for _, k := range keys {
		out.items = append(out.items, core.RatingKey(k))
	}
	return out, true, nil
}

func buildWatchStatus(p Policy, now time.Time, seconds int64, bonus int, sit sitting, hasSitting bool) WatchStatus {
	loc := PolicyLocation(p)
	out := WatchStatus{
		Day: watchDay(now, loc), Timezone: loc.String(), ResetsAt: nextMidnight(now, loc).UTC(),
		LimitMinutes: DailyLimitMinutes(p, now), BonusMinutes: bonus, UsedSeconds: seconds,
		EpisodesInARow: p.EpisodesInARow,
	}
	if out.LimitMinutes > 0 {
		out.Limited = true
		out.LeftSeconds = max(0, int64(out.LimitMinutes+bonus)*60-seconds)
		out.Exhausted = out.LeftSeconds == 0
	}
	if hasSitting && now.Sub(sit.lastActive) < SittingGap {
		out.items = sit.items
		out.sittingFrom = sit.startedAt
		out.SittingItems = len(sit.items)
		if p.EpisodesInARow > 0 && len(sit.items) >= p.EpisodesInARow {
			out.InARowReached = true
			until := sit.lastActive.Add(SittingGap).UTC()
			out.BreakUntil = &until
		}
	}
	return out
}

// WatchStatus reads viewerID's watch time today and current sitting.
func (s *Service) WatchStatus(ctx context.Context, viewerID int64, p Policy, now time.Time) (WatchStatus, error) {
	if s == nil || s.db == nil || viewerID <= 0 {
		return WatchStatus{}, core.ErrUnauthorized
	}
	day := watchDay(now, PolicyLocation(p))
	seconds, bonus, err := readWatchDay(ctx, s.db, viewerID, day)
	if err != nil {
		return WatchStatus{}, err
	}
	sit, ok, err := readSitting(ctx, s.db, viewerID)
	if err != nil {
		return WatchStatus{}, err
	}
	return buildWatchStatus(p, now, seconds, bonus, sit, ok), nil
}

// RecordWatch adds the playback interval [from, to) to viewerID's watch
// time, split at local midnights in the policy zone, and adds items to the
// current sitting. A gap of SittingGap or more since the last playback
// starts a new sitting.
func (s *Service) RecordWatch(ctx context.Context, viewerID int64, p Policy, from, to time.Time, items []core.RatingKey) error {
	if s == nil || s.db == nil || viewerID <= 0 || !from.Before(to) {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, fmt.Sprintf("watch-time/%d", viewerID)); err != nil {
		return err
	}
	sit, ok, err := readSitting(ctx, tx, viewerID)
	if err != nil {
		return err
	}
	// A viewer can stream on multiple nodes. Count only time beyond the
	// previous observation so simultaneous streams use one watch-time budget.
	unrecorded := from
	if ok && sit.lastActive.After(unrecorded) {
		unrecorded = sit.lastActive
	}
	for _, span := range splitByDay(unrecorded, to, PolicyLocation(p)) {
		secs := int64(span.d.Round(time.Second) / time.Second)
		if secs <= 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO safety_watch_days(user_id, day, seconds) VALUES(?,?,?)
ON CONFLICT(user_id, day) DO UPDATE SET seconds=safety_watch_days.seconds+excluded.seconds`, viewerID, span.day, secs); err != nil {
			return err
		}
	}
	if !ok || from.Sub(sit.lastActive) >= SittingGap {
		sit = sitting{startedAt: from}
	}
	for _, key := range items {
		if key != 0 && !slices.Contains(sit.items, key) {
			sit.items = append(sit.items, key)
		}
	}
	if to.After(sit.lastActive) {
		sit.lastActive = to
	}
	keys := make([]int64, 0, len(sit.items))
	for _, k := range sit.items {
		keys = append(keys, int64(k))
	}
	raw, _ := json.Marshal(keys)
	if _, err := tx.ExecContext(ctx, `INSERT INTO safety_watch_sittings(user_id, started_at, last_active, items) VALUES(?,?,?,?)
ON CONFLICT(user_id) DO UPDATE SET started_at=excluded.started_at, last_active=excluded.last_active, items=excluded.items`,
		viewerID, sit.startedAt.Unix(), sit.lastActive.Unix(), string(raw)); err != nil {
		return err
	}
	return tx.Commit()
}

// GrantBonus adds minutes (negative removes) to viewerID's bonus for the
// local day containing now. Bonus belongs to that day: it expires at the
// next local midnight. The day's total stays between 0 and 12 hours.
func (s *Service) GrantBonus(ctx context.Context, viewerID int64, p Policy, minutes int, now time.Time) (WatchStatus, error) {
	if s == nil || s.db == nil || viewerID <= 0 {
		return WatchStatus{}, core.ErrUnauthorized
	}
	if minutes == 0 || minutes < -maxBonusMinutes || minutes > maxBonusMinutes {
		return WatchStatus{}, fmt.Errorf("bonus must be between -%d and %d minutes", maxBonusMinutes, maxBonusMinutes)
	}
	day := watchDay(now, PolicyLocation(p))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WatchStatus{}, err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, fmt.Sprintf("watch-time/%d", viewerID)); err != nil {
		return WatchStatus{}, err
	}
	_, bonus, err := readWatchDay(ctx, tx, viewerID, day)
	if err != nil {
		return WatchStatus{}, err
	}
	bonus = min(maxBonusMinutes, max(0, bonus+minutes))
	if _, err := tx.ExecContext(ctx, `INSERT INTO safety_watch_days(user_id, day, bonus_minutes) VALUES(?,?,?)
ON CONFLICT(user_id, day) DO UPDATE SET bonus_minutes=excluded.bonus_minutes`, viewerID, day, bonus); err != nil {
		return WatchStatus{}, err
	}
	if err := tx.Commit(); err != nil {
		return WatchStatus{}, err
	}
	return s.WatchStatus(ctx, viewerID, p, now)
}

// CheckWatchTime refuses a new item when today's watch time is used up
// or the sitting already started EpisodesInARow items. An item of the
// current sitting is not new: a seek, a resume or a version switch of the
// episode playing re-admits it. A storage error admits: a limit must not
// turn a database hiccup into a refusal.
func (s *Service) CheckWatchTime(ctx context.Context, u *core.User, p Policy, now time.Time) error {
	if s == nil || u == nil || u.IsOwner || !p.HasWatchLimits() {
		return nil
	}
	status, err := s.WatchStatus(ctx, u.ID, p, now)
	if err != nil {
		return err
	}
	loc := PolicyLocation(p)
	if status.Exhausted {
		return &core.ErrBedtime{NextAllowedAt: status.ResetsAt, Limit: core.TimeLimitDailyWatch,
			Message: renderLimitText(defaultDailyStop, 0, core.TimeLimitDailyWatch, status.ResetsAt, loc)}
	}
	if status.InARowReached {
		key := core.AdmissionItem(ctx)
		if key != 0 && !slices.Contains(status.items, key) {
			return &core.ErrBedtime{NextAllowedAt: *status.BreakUntil, Limit: core.TimeLimitItemsInARow,
				Message: renderLimitText(defaultInARowStop, 0, core.TimeLimitItemsInARow, *status.BreakUntil, loc)}
		}
	}
	return nil
}
