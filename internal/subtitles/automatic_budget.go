package subtitles

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("subtitles_auto", 1, `
 CREATE TABLE subtitles_auto_attempts (
 viewer_id INTEGER NOT NULL, rating_key INTEGER NOT NULL,
 token TEXT NOT NULL, retry_at INTEGER NOT NULL, spent INTEGER NOT NULL DEFAULT 0,
 status TEXT NOT NULL, PRIMARY KEY(viewer_id, rating_key));
 CREATE TABLE subtitles_auto_provider_pause (
 provider TEXT PRIMARY KEY, until_at INTEGER NOT NULL);
 `)
	// Legacy attempts did not record a language. Keep their backoff and
	// irreversible spends as title-wide fences.
	store.Register("subtitles_auto", 2, `
 CREATE TABLE subtitles_auto_attempts_by_language (
 viewer_id INTEGER NOT NULL, rating_key INTEGER NOT NULL, language TEXT NOT NULL,
 token TEXT NOT NULL, retry_at INTEGER NOT NULL, spent INTEGER NOT NULL DEFAULT 0,
 status TEXT NOT NULL, PRIMARY KEY(viewer_id, rating_key, language));
 INSERT INTO subtitles_auto_attempts_by_language (viewer_id,rating_key,language,token,retry_at,spent,status)
 SELECT viewer_id,rating_key,'','',retry_at,spent,'cancelled' FROM subtitles_auto_attempts;
 DROP TABLE subtitles_auto_attempts;
 ALTER TABLE subtitles_auto_attempts_by_language RENAME TO subtitles_auto_attempts;
 `)
	store.Register("subtitles_auto", 3, `ALTER TABLE subtitles_auto_attempts ADD COLUMN lookup_key TEXT NOT NULL DEFAULT '';`)
	store.Register("subtitles_auto", 4, `ALTER TABLE subtitles_auto_attempts ADD COLUMN failures INTEGER NOT NULL DEFAULT 0;`)
	store.RegisterViewerPurge("subtitles_auto", []string{"subtitles_auto_attempts"}, func(ctx context.Context, tx *sql.Tx, id int64) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM subtitles_auto_attempts WHERE viewer_id=?`, id)
		return err
	})
	store.RegisterViewerMerge("subtitles_auto", []string{"subtitles_auto_attempts"}, mergeAutomaticBudget)
}

// AutomaticBudget is the shared-database arbitration boundary for automatic
// subtitle work. It does not schedule playback work or authorize a viewer.
// Callers must establish actual playing, effective preferences and current
// manual/source revisions before using it. Cache reads need no reservation.
//
// The spent bit MUST be committed before any quota-consuming provider request.
// Only a clear refusal takes it back. After a crash, a timeout or an ambiguous
// HTTP outcome the file may have been counted: that permits one more request a
// day later, and then none. Attempts are scoped to a viewer, playable title, and
// normalized language. Use the playable episode rating key, never its show/season key.
type AutomaticBudget struct{ db *sql.DB }

const (
	automaticSearchRest    = 6 * time.Hour  // also the least after a refusal
	automaticUncertainRest = 24 * time.Hour // from the request
	automaticLongestRest   = 7 * 24 * time.Hour

	// The column failures counts refusals in its units and requests with an
	// unknown outcome in its tens; its hundreds are the time of the first refusal
	// in Unix seconds. Spend counts the request as unknown until its outcome is
	// known. Two unknown outcomes end the attempts. So does the third refusal, but
	// not on the day of the first: that is a daily limit.
	automaticUnknownOutcome = 10
	automaticFirstRefusal   = 100
	automaticRefusals       = 3
)

// automaticBlocked is the condition under which row t holds back a new attempt at
// the time given twice. A row spent by a version without the column has no
// failures; its retry_at is six hours after its start, and then it gets its one more
// request: most of them were refused, and the row doesn't say which.
func automaticBlocked(t string) string {
	return strings.ReplaceAll(`(t.spent=0 AND t.retry_at>? OR t.spent=1 AND NOT (t.status IN ('error','quota','reserved')
 AND t.failures%100<20 AND t.failures%10<3 AND t.retry_at<=?))`, "t.", t+".")
}

func NewAutomaticBudget(db *sql.DB) *AutomaticBudget { return &AutomaticBudget{db: db} }

// canStartPreparedDownload is a read-only eligibility check for displaying a
// default. Begin and Spend remain the authority when a fetch actually starts.
func (b *AutomaticBudget) canStartPreparedDownload(ctx context.Context, viewer int64, key core.RatingKey, lang string, now time.Time, openSubtitles bool) bool {
	if b == nil || b.db == nil {
		return false
	}
	checkPause := 0
	if openSubtitles {
		checkPause = 1
	}
	var allowed bool
	err := b.db.QueryRowContext(ctx, `SELECT NOT EXISTS (
 SELECT 1 FROM subtitles_auto_attempts WHERE viewer_id=? AND rating_key=? AND language IN (?, '') AND `+automaticBlocked("subtitles_auto_attempts")+`
 ) AND (?=0 OR NOT EXISTS (
 SELECT 1 FROM subtitles_auto_provider_pause WHERE provider='opensubtitles' AND until_at>?
 ))`, viewer, int64(key), langtag.Normalize(lang), now.UnixMilli(), now.UnixMilli(), checkPause, now.UnixMilli()).Scan(&allowed)
	return err == nil && allowed
}

// AutomaticAttempt is an opaque fencing token for one search attempt. It cannot
// be constructed outside this package. A replacement search invalidates it.
type AutomaticAttempt struct {
	viewer          int64
	key             core.RatingKey
	language, token string
}

var ErrAutomaticBudgetUnavailable = errors.New("automatic subtitle budget unavailable")

// Begin reserves search work, with a durable six-hour negative/retry boundary.
// Expiry allows another search, and another download as far as automaticBlocked does.
// SQL errors fail closed.
func (b *AutomaticBudget) Begin(ctx context.Context, viewer int64, key core.RatingKey, language string, now time.Time) (AutomaticAttempt, bool, error) {
	language = langtag.Normalize(language)
	if b == nil || b.db == nil || viewer <= 0 || language == "" || (key.Kind() != core.KindMovie && key.Kind() != core.KindEpisode) {
		return AutomaticAttempt{}, false, ErrAutomaticBudgetUnavailable
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return AutomaticAttempt{}, false, err
	}
	a := AutomaticAttempt{viewer: viewer, key: key, language: language, token: hex.EncodeToString(nonce[:])}
	result, err := b.db.ExecContext(ctx, `INSERT INTO subtitles_auto_attempts(viewer_id,rating_key,language,token,retry_at,spent,status)
 SELECT ?,?,?,?,?,0,'searching' WHERE NOT EXISTS
 (SELECT 1 FROM subtitles_auto_attempts WHERE viewer_id=? AND rating_key=? AND language='' AND (spent=1 OR retry_at>?))
 ON CONFLICT(viewer_id,rating_key,language) DO UPDATE SET token=excluded.token,retry_at=excluded.retry_at,status='searching',lookup_key='',
 failures=CASE WHEN subtitles_auto_attempts.spent=1 AND subtitles_auto_attempts.failures=0 THEN 10 ELSE subtitles_auto_attempts.failures END,spent=0
 WHERE NOT `+automaticBlocked("subtitles_auto_attempts"),
		viewer, int64(key), language, a.token, now.Add(automaticSearchRest).UnixMilli(), viewer, int64(key), now.UnixMilli(), now.UnixMilli(), now.UnixMilli())
	if err != nil {
		return AutomaticAttempt{}, false, err
	}
	n, err := result.RowsAffected()
	return a, n == 1 && err == nil, err
}

// Spend commits the reservation of one request. A false result MUST prohibit the
// download. This conditional write also fences expired/replaced search workers.
// Repeated Spend calls with the same token are false (not idempotent permission).
func (b *AutomaticBudget) Spend(ctx context.Context, a AutomaticAttempt, now time.Time, openSubtitles bool) (bool, error) {
	if b == nil || b.db == nil || a.token == "" {
		return false, ErrAutomaticBudgetUnavailable
	}
	result, err := b.db.ExecContext(ctx, `UPDATE subtitles_auto_attempts SET spent=1,status='reserved',retry_at=?,failures=failures+?
 WHERE viewer_id=? AND rating_key=? AND language=? AND token=? AND spent=0 AND status='searching' AND retry_at>?
 AND NOT EXISTS (SELECT 1 FROM subtitles_auto_attempts WHERE viewer_id=? AND rating_key=? AND language='' AND spent=1)
 AND (?=0 OR NOT EXISTS (SELECT 1 FROM subtitles_auto_provider_pause WHERE provider='opensubtitles' AND until_at>?))`,
		now.Add(automaticUncertainRest).UnixMilli(), automaticUnknownOutcome, a.viewer, int64(a.key), a.language, a.token, now.UnixMilli(), a.viewer, int64(a.key), openSubtitles, now.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1 && err == nil, err
}

// refused takes a spent reservation back after a clear refusal, which counts no
// file. The attempts rest as long as the service says, at least six hours. The
// third refusal ends them, or if the first was less than a day ago, they rest
// until that day is over. A service that was still resting was not asked, which is
// no refusal.
func (b *AutomaticBudget) refused(ctx context.Context, a AutomaticAttempt, r *refusedError, now time.Time) error {
	if b == nil || b.db == nil || a.token == "" {
		return ErrAutomaticBudgetUnavailable
	}
	// Nobody else writes the row while it is reserved with this token.
	const mine = ` WHERE viewer_id=? AND rating_key=? AND language=? AND token=? AND spent=1 AND status='reserved'`
	key := []any{a.viewer, int64(a.key), a.language, a.token}
	var failures int64
	if err := b.db.QueryRowContext(ctx, `SELECT failures FROM subtitles_auto_attempts`+mine, key...).Scan(&failures); err != nil {
		return err
	}
	failures -= automaticUnknownOutcome
	until, ended := now.Add(automaticSearchRest), 0
	if r.until.After(until) {
		until = r.until
	}
	if !r.unasked {
		failures++
		if failures < automaticFirstRefusal {
			failures += now.Unix() * automaticFirstRefusal
		}
		if failures%10 >= automaticRefusals {
			if day := time.Unix(failures/automaticFirstRefusal, 0).Add(24 * time.Hour); !now.Before(day) {
				ended = 1
			} else if day.After(until) {
				until = day
			}
		}
	}
	if last := now.Add(automaticLongestRest); until.After(last) {
		until = last
	}
	_, err := b.db.ExecContext(ctx, `UPDATE subtitles_auto_attempts SET status='quota',retry_at=?,failures=?,spent=?`+mine,
		append([]any{until.UnixMilli(), failures, ended}, key...)...)
	return err
}

// Finish stores bounded, secret-free machine status. It never refunds a spent
// reservation. Failure to persist a status cannot turn an uncertain request into
// a retry. A search finishing after replacement cannot change the new worker.
func (b *AutomaticBudget) Finish(ctx context.Context, a AutomaticAttempt, status string) error {
	return b.finish(ctx, a, status, "")
}

func (b *AutomaticBudget) finish(ctx context.Context, a AutomaticAttempt, status, lookupKey string) error {
	if b == nil || b.db == nil || a.token == "" {
		return ErrAutomaticBudgetUnavailable
	}
	switch status {
	case "no_match", "cancelled", "quota", "error", "cached", "attached", "paused":
	default:
		return errors.New("invalid automatic subtitle status")
	}
	_, err := b.db.ExecContext(ctx, `UPDATE subtitles_auto_attempts SET status=?,lookup_key=?,
 retry_at=CASE WHEN ?='paused' THEN COALESCE((SELECT until_at FROM subtitles_auto_provider_pause WHERE provider='opensubtitles'),retry_at) ELSE retry_at END
 WHERE viewer_id=? AND rating_key=? AND language=? AND token=?`, status, lookupKey, status, a.viewer, int64(a.key), a.language, a.token)
	return err
}

// Pause persists the provider's complete Retry-After/quota deadline, without
// shortening it to an HTTP worker's wait budget. A shorter concurrent pause never
// overrides a longer one. Call this before finishing a quota-limited attempt.
func (b *AutomaticBudget) Pause(ctx context.Context, until time.Time) error {
	if b == nil || b.db == nil {
		return ErrAutomaticBudgetUnavailable
	}
	_, err := b.db.ExecContext(ctx, `INSERT INTO subtitles_auto_provider_pause(provider,until_at) VALUES('opensubtitles',?)
 ON CONFLICT(provider) DO UPDATE SET until_at=excluded.until_at
 WHERE subtitles_auto_provider_pause.until_at<excluded.until_at`, until.UnixMilli())
	return err
}

func (b *AutomaticBudget) openSubtitlesPaused(ctx context.Context, now time.Time) (bool, error) {
	var paused bool
	err := b.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM subtitles_auto_provider_pause WHERE provider='opensubtitles' AND until_at>?)`, now.UnixMilli()).Scan(&paused)
	return paused, err
}

// fallbackPaused reports a pause that began after the attempt's reservation: it
// covers only the first match, and a later one may come from OpenSubtitles.
func (b *AutomaticBudget) fallbackPaused(ctx context.Context, c Candidate, now time.Time) bool {
	if c.ProviderID != "opensubtitles" {
		return false
	}
	paused, err := b.openSubtitlesPaused(ctx, now)
	return paused || err != nil
}

// AutomaticStatus is safe for structured logs and an owner status adapter. No
// credentials, release names, URLs or raw provider responses are stored here.
type AutomaticStatus struct {
	Status  string
	Spent   bool
	RetryAt time.Time
}

func (b *AutomaticBudget) recentLookupMiss(ctx context.Context, viewer int64, key core.RatingKey, lang, lookupKey string, now time.Time) bool {
	var found bool
	err := b.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM subtitles_auto_attempts
 WHERE viewer_id=? AND rating_key=? AND language=? AND status='no_match' AND lookup_key=? AND retry_at>?)`,
		viewer, int64(key), lang, lookupKey, now.UnixMilli()).Scan(&found)
	return err == nil && found
}

func (b *AutomaticBudget) Status(ctx context.Context, viewer int64, key core.RatingKey, language string) (AutomaticStatus, error) {
	if b == nil || b.db == nil {
		return AutomaticStatus{}, ErrAutomaticBudgetUnavailable
	}
	var out AutomaticStatus
	var spent int
	var retry int64
	err := b.db.QueryRowContext(ctx, `SELECT status,spent,retry_at FROM subtitles_auto_attempts WHERE viewer_id=? AND rating_key=? AND language=?`, viewer, int64(key), langtag.Normalize(language)).Scan(&out.Status, &spent, &retry)
	out.Spent = spent != 0
	out.RetryAt = time.UnixMilli(retry)
	return out, err
}

// Merge preserves either identity's spent bit and invalidates in-flight searches.
func mergeAutomaticBudget(ctx context.Context, tx *sql.Tx, from, into int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO subtitles_auto_attempts(viewer_id,rating_key,language,token,retry_at,spent,status,failures)
 SELECT ?,rating_key,language,'',retry_at,spent,'cancelled',failures FROM subtitles_auto_attempts WHERE viewer_id=?
 ON CONFLICT(viewer_id,rating_key,language) DO UPDATE SET token='',status='cancelled',
 failures=CASE WHEN excluded.failures>subtitles_auto_attempts.failures THEN excluded.failures ELSE subtitles_auto_attempts.failures END,
 spent=CASE WHEN excluded.spent>subtitles_auto_attempts.spent THEN excluded.spent ELSE subtitles_auto_attempts.spent END,
 retry_at=CASE WHEN excluded.retry_at>subtitles_auto_attempts.retry_at THEN excluded.retry_at ELSE subtitles_auto_attempts.retry_at END`, into, from)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM subtitles_auto_attempts WHERE viewer_id=?`, from)
	return err
}
