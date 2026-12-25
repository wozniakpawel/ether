package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func init() {
	// Older rows kept only digital/disc dates. A missing home date on such
	// a row provides no evidence that the movie ever had a cinema release.
	store.RegisterAfter("catalog_theatrical_evidence", "catalog")
	store.Register("catalog_theatrical_evidence", 1, `
ALTER TABLE catalog_home_release ADD COLUMN theatrical INTEGER NOT NULL DEFAULT -1;
CREATE INDEX catalog_home_release_legacy ON catalog_home_release(attempted_at,key) WHERE checked=1 AND theatrical=-1;
`)
}

// homeReleaseAge is the owner-approved cinema-to-home admission window.
const homeReleaseAge = 120 * 24 * time.Hour

// HomeReleaseAgeAdmitted reports admission based on a known cinema date.
func HomeReleaseAgeAdmitted(t *core.Title, now time.Time) bool {
	return t.Type == core.TypeMovie && !t.Released.IsZero() && t.Released.Before(now.Add(-homeReleaseAge))
}

// MovieEvidenceCutoff bounds the configurable evidence window by cinema-age admission.
func MovieEvidenceCutoff(now time.Time, evidenceDays int) int64 {
	return max(now.Add(-time.Duration(evidenceDays)*24*time.Hour).Unix(), homeReleaseCutoff(now)-1)
}

// MovieHomeReleaseAdmitted is the one digital-mode release rule for a movie,
// shared by the catalogue gate and viewer discovery (homeReleaseAdmissionSQL
// is its SQL form). home is the stored earliest digital or physical date,
// zero when none is known. A known date decides, shifted by offsetDays; only
// without one does a cinema release older than homeReleaseAge stand in.
func MovieHomeReleaseAdmitted(t *core.Title, home, now time.Time, offsetDays int) bool {
	if !home.IsZero() {
		return !HomeReleaseAdmission(home, offsetDays).After(now)
	}
	return HomeReleaseAgeAdmitted(t, now)
}

func homeReleaseCutoff(now time.Time) int64 {
	cutoff := now.Add(-homeReleaseAge)
	if cutoff.Nanosecond() != 0 {
		return cutoff.Unix() + 1
	}
	return cutoff.Unix()
}

// HomeReleaseAdmission shifts a known home release date by
// offsetDays (negative admits earlier, positive later).
func HomeReleaseAdmission(earliest time.Time, offsetDays int) time.Time {
	if earliest.IsZero() || offsetDays == 0 {
		return earliest
	}
	return earliest.Add(time.Duration(offsetDays) * 24 * time.Hour)
}

func homeReleaseDeadline(now time.Time, offsetDays int) int64 {
	return now.Add(-time.Duration(offsetDays) * 24 * time.Hour).Unix()
}

// homeReleaseVisible applies MovieHomeReleaseAdmitted to a hydrated title:
// a known future digital date is never overridden by cinema age.
func homeReleaseVisible(t *core.Title, now time.Time, offsetDays int) bool {
	if t.ManualType != "" {
		return t.IsReleased(now)
	}
	if t.Type != core.TypeMovie {
		return true
	}
	var home time.Time
	if t.HomeReleaseChecked {
		home = t.HomeReleased
	}
	return MovieHomeReleaseAdmitted(t, home, now, offsetDays)
}

func (c *Catalog) homeVisible(t *core.Title) bool {
	return c.homeVisibleAt(context.Background(), t, c.now(), c.config().HomeReleaseOffsetDays)
}

func (c *Catalog) homeVisibleAt(ctx context.Context, t *core.Title, now time.Time, offsetDays int) bool {
	return homeReleaseVisible(t, now, offsetDays) ||
		t.Type == core.TypeMovie && t.IsReleased(now) && c.observedHomeRelease(ctx, t.Key)
}

// homeReleaseAdmissionSQL is MovieHomeReleaseAdmitted for the movie row
// alias, plus an observed home release. The catalogue gate and viewer
// discovery both use it, so pages, totals and continuations agree with the
// in-process checks.
//
// Its EXISTS sit inside an OR; LIMIT 1 OFFSET 0 keeps each a per-row key
// probe on PostgreSQL, which otherwise hashes it and reads the whole of
// catalog_home_release per request. SQLite probes by key either way and
// needs the LIMIT for the OFFSET.
func homeReleaseAdmissionSQL(alias string, now time.Time, offsetDays int) (string, []any) {
	return "(" + alias + ".release_known=1 AND " + alias + ".released_ts<? AND NOT EXISTS (SELECT 1 FROM catalog_home_release hk WHERE hk.key=" + alias + ".key AND hk.checked=1 AND hk.earliest_ts<>0 LIMIT 1 OFFSET 0)) OR EXISTS (SELECT 1 FROM catalog_home_release hr WHERE hr.key=" + alias + ".key AND hr.checked=1 AND hr.earliest_ts<>0 AND hr.earliest_ts<=? LIMIT 1 OFFSET 0) OR " + observedHomeReleaseSQL(alias+".key"),
		[]any{homeReleaseCutoff(now), homeReleaseDeadline(now, offsetDays)}
}

// digitalDiscoverySQL is the viewer's digital-mode discovery gate for the
// row alias: movies pass by homeReleaseAdmissionSQL, the same rule the
// catalogue gate applies. Manual, local, upcoming (when shown) and actively
// playing movies bypass it, as in the availability service. upcomingAt is
// the caller's clock for the upcoming-movie window.
func (c *Catalog) digitalDiscoverySQL(alias string, f core.Filter, now time.Time, upcomingAt int64) (string, []any) {
	localStart := int64(core.LocalKey(0))
	admit, admitArgs := homeReleaseAdmissionSQL(alias, now, f.HomeReleaseOffsetDays)
	if len(f.AvailabilityKeepKeys) > 0 {
		admit += " OR " + alias + ".key IN (" + placeholders(len(f.AvailabilityKeepKeys)) + ")"
	}
	args := []any{localStart, localStart + 1_000_000_000_000_000, upcomingAt, flagInt(c.config().ShowUpcomingMovies)}
	args = append(args, admitArgs...)
	for _, key := range f.AvailabilityKeepKeys {
		args = append(args, key)
	}
	return "(" + alias + ".type<>'movie' OR " + alias + ".manual_type<>'' OR (" + alias + ".key>=? AND " + alias + ".key<?) OR (" + alias + ".release_known=1 AND " + alias + ".released_ts>? AND ?<>0) OR (" + admit + "))", args
}

// homeReleaseSQL is the catalogue's digital-mode gate for every row type.
func homeReleaseSQL(alias string, now time.Time, offsetDays int) (string, []any) {
	admit, args := homeReleaseAdmissionSQL(alias, now, offsetDays)
	return "(" + alias + ".type<>'movie' OR " + alias + ".manual_type<>'' OR " + admit + ")", args
}

func (c *Catalog) hydrateHomeRelease(ctx context.Context, items []core.Title) error {
	if len(items) == 0 {
		return nil
	}
	idx := make(map[core.RatingKey][]int, len(items))
	keys := make([]any, 0, len(items))
	for i := range items {
		if _, ok := idx[items[i].Key]; !ok {
			keys = append(keys, int64(items[i].Key))
		}
		idx[items[i].Key] = append(idx[items[i].Key], i)
		items[i].HomeReleaseChecked = false
		items[i].HomeReleased = time.Time{}
		items[i].HomeReleaseFallbackAdmitted = false
	}
	ph, args := c.hydrationKeys(keys)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `SELECT t.key,COALESCE(h.checked,0),COALESCE(h.earliest_ts,0),COALESCE(h.fallback_admitted,0),t.released_ts,t.year FROM catalog_titles t LEFT JOIN catalog_home_release h ON t.key=h.key WHERE t.key IN (`+ph+`)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key, ts, released int64
		var checked, admitted, year int
		if err := rows.Scan(&key, &checked, &ts, &admitted, &released, &year); err != nil {
			return err
		}
		for _, i := range idx[core.RatingKey(key)] {
			items[i].Released = time.Time{}
			if released != 0 {
				items[i].Released = time.Unix(released, 0).UTC()
			}
			items[i].Year = year
			items[i].HomeReleaseChecked = checked != 0
			items[i].HomeReleaseFallbackAdmitted = admitted != 0
			if ts != 0 {
				items[i].HomeReleased = time.Unix(ts, 0).UTC()
			}
		}
	}
	return rows.Err()
}

func saveHomeReleases(ctx context.Context, tx *sql.Tx, t core.Title, dates *tmdb.ReleaseDates, now int64) error {
	type homeDate struct {
		country string
		kind    int
		ts      int64
	}
	var earliest time.Time
	theatrical := 0
	want := map[homeDate]bool{}
	for _, country := range dates.Results {
		for _, release := range country.ReleaseDate {
			if release.Type >= 1 && release.Type <= 3 {
				theatrical = 1
			}
			if release.Type < 1 || release.Type > 6 {
				continue
			}
			date := tmdb.ParseDate(strings.SplitN(release.ReleaseDate, "T", 2)[0])
			if date.IsZero() {
				continue
			}
			if release.Type >= 4 && (earliest.IsZero() || date.Before(earliest)) {
				earliest = date
			}
			want[homeDate{strings.ToUpper(country.ISO3166), release.Type, date.Unix()}] = true
		}
	}
	// A refresh usually brings the same dates; rewriting them would fire the
	// viewer-policy triggers for nothing.
	same := true
	rows, err := tx.QueryContext(ctx, `SELECT country,kind,released_ts FROM catalog_home_release_dates WHERE key=?`, int64(t.Key))
	if err != nil {
		return err
	}
	n := 0
	for rows.Next() {
		var d homeDate
		if err := rows.Scan(&d.country, &d.kind, &d.ts); err != nil {
			rows.Close()
			return err
		}
		same = same && want[d]
		n++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if !same || n != len(want) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_home_release_dates WHERE key=?`, int64(t.Key)); err != nil {
			return err
		}
		var args []any
		for d := range want {
			args = append(args, int64(t.Key), d.country, d.kind, d.ts)
		}
		for start := 0; start < len(args); start += 800 {
			part := args[start:min(start+800, len(args))]
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES `+valueRows(len(part)/4, 4)+` ON CONFLICT DO NOTHING`, part...); err != nil {
				return err
			}
		}
	}
	var ts int64
	if !earliest.IsZero() {
		ts = earliest.Unix()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO catalog_home_release(key,checked,earliest_ts,attempted_at,theatrical) VALUES(?,1,?,?,?) ON CONFLICT(key) DO UPDATE SET checked=1,earliest_ts=excluded.earliest_ts,attempted_at=excluded.attempted_at,theatrical=excluded.theatrical`, int64(t.Key), ts, now, theatrical)
	return err
}

// TheatricalOnlyMovies requires positive cinema evidence and no dated home release.
func (c *Catalog) TheatricalOnlyMovies(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]bool {
	out := map[core.RatingKey]bool{}
	if len(keys) == 0 {
		return out
	}
	filter, args := c.keyMembership("key", false, keys)
	rows, err := c.db.QueryContext(ctx, `SELECT key FROM catalog_home_release
		WHERE checked=1 AND theatrical=1 AND earliest_ts=0 AND `+filter, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err == nil {
			out[key] = true
		}
	}
	return out
}

func (c *Catalog) HomeReleases(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]time.Time, error) {
	out := map[core.RatingKey]time.Time{}
	if len(keys) == 0 {
		return out, nil
	}
	filter, args := c.keyMembership("key", false, keys)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `SELECT key,earliest_ts FROM catalog_home_release WHERE checked=1 AND `+filter, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var key, ts int64
		if err = rows.Scan(&key, &ts); err != nil {
			rows.Close()
			return nil, err
		}
		if ts != 0 {
			out[core.RatingKey(key)] = time.Unix(ts, 0).UTC()
		} else {
			out[core.RatingKey(key)] = time.Time{}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	return out, nil
}

// A recent exact search hit may have only TMDB's cinema date. Check one
// such movie before applying the digital release gate, using the same
// detail refresh as an item open and only on searches that can wait.
func (c *Catalog) checkExactSearchMovieHomeRelease(ctx context.Context, q searchQuery, items []core.Title) {
	if c.config().ReleaseMode != config.ModeDigital || !core.ExplicitSearch(ctx) || noReadWait(ctx) || !c.TMDBConfigured() || q.join == "" {
		return
	}
	for i := range items {
		t := &items[i]
		if t.Key.Kind() != core.KindMovie || t.Key.Allocated() || t.ManualType != "" || c.homeVisible(t) ||
			strings.Join(searchWords(t.Title), "") != q.join {
			continue
		}
		if err := c.hydrateHomeRelease(ctx, items[i:i+1]); err != nil || t.HomeReleaseChecked || c.homeVisible(t) {
			return
		}
		id := t.Key.TMDB()
		key := movieRefreshKey(id)
		if !c.refreshMissed(key) && c.hydrateSearchMovieDetails(ctx, key, id) == nil {
			if st, err := c.loadByKey(ctx, t.Key); err == nil {
				score := t.SearchScore
				*t = st.t
				t.SearchScore = score
			}
		}
		return
	}
}

// hydrateSearchMovieDetails refreshes one movie for the exact-search release
// check. A read wait budget is an allowance for TMDB, so it bounds only the
// provider response. Once TMDB has answered, the check waits for the title's
// own commit like any detail refresh: the release gate reads the stored
// dates, and a slow local commit must not hide a released movie.
func (c *Catalog) hydrateSearchMovieDetails(ctx context.Context, key string, id int64) error {
	if providerAwaited(ctx) {
		return c.awaitSearchMovieDetails(ctx, key, id)
	}
	budget, ok := ctx.Value(waitBudgetKey{}).(*waitBudget)
	if !ok {
		return c.hydrate(ctx, key, searchRemoteWait, func(ctx context.Context) error {
			return c.fetchMovieDetails(ctx, id)
		})
	}
	allowance := min(searchRemoteWait, time.Duration(budget.remaining.Load()))
	if allowance <= 0 {
		return errHydrating
	}
	start := time.Now()
	answered := make(chan struct{})
	var once sync.Once
	done := make(chan error, 1)
	go func() {
		// A joined refresh started elsewhere never reports its TMDB answer;
		// the allowance below then bounds the whole wait.
		// Reads nested in the refresh keep the caller's provider allowance.
		done <- c.hydrate(WithReadWaitBudget(ctx, searchRemoteWait), key, searchRemoteWait, func(ctx context.Context) error {
			ctx = context.WithValue(ctx, waitBudgetKey{}, budget)
			return c.fetchMovieDetailsThen(ctx, id, func() { once.Do(func() { close(answered) }) })
		})
	}()
	timer := time.NewTimer(allowance)
	defer timer.Stop()
	select {
	case err := <-done:
		budget.remaining.Add(-int64(time.Since(start)))
		return err
	case <-answered:
		budget.remaining.Add(-int64(time.Since(start)))
		return <-done
	case <-timer.C:
		budget.remaining.Add(-int64(allowance))
		return errHydrating
	}
}

// awaitSearchMovieDetails is the release check for a search whose response
// waits for the provider (providerAwaited). TMDB's answer is bounded by the
// provider request allowance, as every search lookup is; once TMDB has
// answered, the check waits for the title's commit, because the release gate
// reads the stored dates, but no longer than searchPatience.
func (c *Catalog) awaitSearchMovieDetails(ctx context.Context, key string, id int64) error {
	patience := time.NewTimer(searchPatience(ctx))
	defer patience.Stop()
	answered := make(chan struct{})
	var once sync.Once
	h := c.startHydration(ctx, key, true, true, patience.C, func(ctx context.Context) (any, error) {
		return nil, c.fetchMovieDetailsThen(ctx, id, func() { once.Do(func() { close(answered) }) })
	})
	if h == nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return errHydrating
	}
	finished := func() error {
		select {
		case <-h.published:
			return nil
		case <-h.done:
			if h.isPublished() {
				return nil
			}
			return h.err
		case <-patience.C:
			return errHydrating
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// A joined refresh started elsewhere never reports its TMDB answer;
	// the provider allowance then bounds the whole wait.
	provider := time.NewTimer(explicitTMDBSearchWait)
	defer provider.Stop()
	select {
	case <-answered:
		return finished()
	case <-h.published:
		return nil
	case <-h.done:
		if h.isPublished() {
			return nil
		}
		return h.err
	case <-provider.C:
		return errHydrating
	case <-patience.C:
		return errHydrating
	case <-ctx.Done():
		return ctx.Err()
	}
}

// BackfillHomeReleases fetches at most limit details, never from a browse.
// Missing and future dates are revisited daily; failures also cool down for a
// day so an unavailable title cannot starve the remaining catalogue.
// Recent movies and older browsable movies share the same request budget.
func (c *Catalog) BackfillHomeReleases(ctx context.Context, limit int) (int, error) {
	return c.backfillHomeReleases(ctx, limit, false)
}

func (c *Catalog) backfillHomeReleases(ctx context.Context, limit int, legacyOnly bool) (int, error) {
	now := c.now().Unix()
	dayAgo := now - int64((24 * time.Hour).Seconds())
	if legacyOnly {
		return c.readHomeReleases(ctx, limit, now, true, `SELECT t.key,t.tmdb_id FROM catalog_home_release h JOIN catalog_titles t ON t.key=h.key
 WHERE h.checked=1 AND h.theatrical=-1 AND h.attempted_at<=? AND t.type='movie' AND t.tmdb_id>0
 AND t.adult=0 ORDER BY h.attempted_at,h.key LIMIT ?`, dayAgo, limit)
	}
	return c.readHomeReleases(ctx, limit, now, false, `SELECT t.key,t.tmdb_id FROM catalog_titles t LEFT JOIN catalog_home_release h ON h.key=t.key
 WHERE t.type='movie' AND t.tmdb_id>0 AND t.adult=0 AND t.release_known=1 AND t.released_ts<=?
 AND (t.released_ts>=? OR t.browsable=1)
 AND (h.key IS NULL OR (h.attempted_at<=? AND (h.checked=0 OR h.earliest_ts=0 OR h.earliest_ts>? OR h.attempted_at<=?)))
 ORDER BY COALESCE(h.attempted_at,0), t.browsable DESC, t.popularity DESC,t.key LIMIT ?`,
		now, now-int64(settledReleaseAge.Seconds()), dayAgo, now-int64((30*24*time.Hour).Seconds()), now-int64((90*24*time.Hour).Seconds()), limit)
}

// recheckCinemaMovies asks again, once a day, about movies in cinemas that had
// no home date. Their home copies are refused until one is known, in every
// release mode.
func (c *Catalog) recheckCinemaMovies(ctx context.Context, limit int) (int, error) {
	now := c.now().Unix()
	return c.readHomeReleases(ctx, limit, now, true, `SELECT t.key,t.tmdb_id FROM catalog_home_release h JOIN catalog_titles t ON t.key=h.key
 WHERE h.checked=1 AND h.theatrical=1 AND h.attempted_at<=? AND t.type='movie' AND t.tmdb_id>0 AND t.adult=0
 AND t.released_ts<=? AND t.released_ts>=?
 AND NOT EXISTS (SELECT 1 FROM catalog_home_release_dates d WHERE d.key=h.key AND d.kind IN (4,5) AND d.released_ts<=?)
 ORDER BY h.attempted_at,h.key LIMIT ?`,
		now-int64((24*time.Hour).Seconds()), now, now-int64((30*24*time.Hour).Seconds()), now, limit)
}

func (c *Catalog) readHomeReleases(ctx context.Context, limit int, now int64, datesOnly bool, query string, args ...any) (int, error) {
	if !c.TMDBConfigured() || limit <= 0 || !c.demanded(false) {
		return 0, nil
	}
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	type movie struct {
		key, id int64
	}
	var movies []movie
	for rows.Next() {
		var m movie
		if err = rows.Scan(&m.key, &m.id); err != nil {
			rows.Close()
			return 0, err
		}
		movies = append(movies, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	count := 0
	for _, m := range movies {
		if err = ctx.Err(); err != nil {
			return count, err
		}
		read, err := c.readHomeRelease(ctx, core.RatingKey(m.key), m.id, now, datesOnly)
		if err != nil {
			return count, err
		}
		if read {
			count++
		}
	}
	return count, nil
}

// readHomeRelease fetches one movie's details for its release dates. The
// attempt is stored first, so a failure cools down for a day as well.
func (c *Catalog) readHomeRelease(ctx context.Context, key core.RatingKey, id, now int64, datesOnly bool) (bool, error) {
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_home_release(key,attempted_at) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET attempted_at=excluded.attempted_at`, int64(key), now); err != nil {
		return false, err
	}
	d, err := c.tmdb().MovieDetails(ctx, id)
	if err != nil || d == nil || (datesOnly && d.ReleaseDates == nil) {
		return false, nil
	}
	t := c.movieDetailsToTitle(ctx, d)
	return true, c.upsert(ctx, t, upsertOpts{browsable: c.meetsThreshold(t), detail: true, releaseDates: d.ReleaseDates})
}

// ReadReleaseDates asks TMDB for the release dates of a movie that has copies
// but was never asked about, at most once a day, and returns the stored title.
// It is for background work, which can wait for the answer.
func (c *Catalog) ReadReleaseDates(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if key.Kind() == core.KindMovie && !key.Allocated() && key.TMDB() > 0 && c.TMDBConfigured() && c.demanded(false) {
		var attempted int64
		err := c.db.QueryRowContext(ctx, `SELECT attempted_at FROM catalog_home_release WHERE key=?`, int64(key)).Scan(&attempted)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if now := c.now().Unix(); attempted <= now-int64((24*time.Hour).Seconds()) {
			ask, cancel := context.WithTimeout(tmdb.Background(ctx), releaseDatesWait)
			defer cancel()
			if _, err := c.readHomeRelease(ask, key, key.TMDB(), now, true); err != nil {
				return nil, err
			}
		}
	}
	return c.CachedTitle(ctx, key)
}

const releaseDatesWait = 10 * time.Second
