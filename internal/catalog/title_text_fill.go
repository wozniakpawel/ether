package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// Two workers fetch what the sync has not brought in, both as background
// TMDB work that yields to anything a viewer waits for:
//
//   - RunTitleTexts, on every node, fetches titles a viewer was just shown
//     without a translation. The queue is bounded and drops what does not fit;
//     the title is queued again the next time it is shown.
//   - titleTextBackfillLoop, on the leader, fetches films and shows ahead of
//     time: members of collections and local files first, then the most
//     popular. Seasons and episodes come only on demand, a season a request.
//
// A third, titleTextRemovalLoop in title_text_remove.go, also on the leader,
// removes the text of a language no viewer reads any more.
//
// The two share one limit on a node: together they start at most four
// requests a second there. The fill also rests while somebody is watching,
// as the first sync of a library does.
//
// A request that fails (a key TMDB refuses, its limit, no network) rests both:
// a minute, then twice as long after each further failure, up to an hour.
// Nothing is asked or queued meanwhile. A failure that is about one title, a
// server error or a reply that cannot be read for that id, rests nothing: the
// title is passed over for a day and the next is asked. Three of those in a
// row without an answer between them are taken for TMDB itself and rest both.
const (
	titleTextQueue    = 512
	titleTextGap      = 250 * time.Millisecond // at most four requests a second, the fill and the queue together
	titleTextQuiet    = 5 * time.Minute        // the fill looks again this long after it saw somebody watching
	titleTextPopular  = 5000                   // films and shows fetched ahead per language
	titleTextPass     = 200
	titleTextStore    = 50
	titleTextIdle     = time.Hour
	titleTextRetry    = time.Minute
	titleTextRestMax  = time.Hour
	titleTextSkip     = 24 * time.Hour // before a title with an unusable reply is asked again
	titleTextUnusable = 3              // unusable replies in a row that mean TMDB, not the titles
	titleTextStale    = 30 * 24 * time.Hour
	titleTextNewStale = 24 * time.Hour // a season or episode without a translation yet
)

// titleTextJob is one TMDB request: a film, a show, or a whole season.
// language matters only for a season; films and shows return every language.
// Without a key it is the genre names of language (genre_text.go).
type titleTextJob struct {
	language string
	key      core.RatingKey
}

type titleTextState struct {
	languages atomic.Pointer[func(context.Context) []string]
	gen       atomic.Uint64
	gap       time.Duration // tests only; zero means titleTextGap

	once      sync.Once
	queue     chan titleTextJob
	wake      chan struct{}
	unread    chan struct{} // wakes the removal (title_text_remove.go)
	mu        sync.Mutex
	genres    map[string]genreText // genre_text.go
	pending   map[titleTextJob]bool
	failures  int                        // requests that failed in a row
	unusable  int                        // replies in a row that were about one title
	skipped   map[titleTextJob]time.Time // titles passed over, and until when
	restUntil time.Time                  // nothing is asked or queued before
	next      time.Time                  // when the next request may start
	watched   atomic.Pointer[func() bool]

	bus *clusterbus.Invalidator // SetTitleTextBus

	language atomic.Pointer[func(context.Context) string] // SetViewerLanguage

	read        atomic.Pointer[func(context.Context) ([]string, error)] // SetViewerLanguagesRead
	removeChunk int                                                     // tests only; zero means titleTextRemoveChunk
	removePause func(context.Context, time.Duration) bool               // tests only; nil means sleepCtx
	names       translatedNames                                         // title_text_search.go
}

func (s *titleTextState) init() {
	s.once.Do(func() {
		s.queue = make(chan titleTextJob, titleTextQueue)
		s.wake = make(chan struct{}, 1)
		s.unread = make(chan struct{}, 1)
		s.pending = map[titleTextJob]bool{}
		s.genres = map[string]genreText{}
	})
}

// WakeTitleTexts starts a backfill pass, for a language just chosen, and a
// pass of the removal, for one just left. Both run on the leader: the store
// of the choices calls this on every node when any of them saved one
// (viewerlang.Store.SetBus).
func (c *Catalog) WakeTitleTexts() {
	c.titleText.init()
	for _, wake := range []chan struct{}{c.titleText.wake, c.titleText.unread} {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// SetTitleTextYield names the question the fill asks before each request:
// is somebody watching? While the answer is yes it asks TMDB for nothing.
func (c *Catalog) SetTitleTextYield(watched func() bool) {
	c.titleText.watched.Store(&watched)
}

// titleTextHold is how long the fill has to wait before its next request:
// while somebody watches, and for the rest after a failure.
func (c *Catalog) titleTextHold() time.Duration {
	if fn := c.titleText.watched.Load(); fn != nil && *fn != nil && (*fn)() {
		return titleTextQuiet
	}
	return c.titleTextRest()
}

// reserve takes the next request slot and returns how long its request
// waits for it. Slots are gap apart, whoever takes them.
func (s *titleTextState) reserve(now time.Time, gap time.Duration) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := now
	if s.next.After(at) {
		at = s.next
	}
	s.next = at.Add(gap)
	return at.Sub(now)
}

// titleTextTurn waits for the slot of the next request, the fill's or the
// queue's.
func (c *Catalog) titleTextTurn(ctx context.Context) bool {
	wait := c.titleText.reserve(time.Now(), c.titleTextPause())
	return wait <= 0 || sleepCtx(ctx, wait)
}

// titleTextRefused notes a failed request and starts the rest after it.
func (c *Catalog) titleTextRefused() {
	s := &c.titleText
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures++
	s.restUntil = c.now().Add(titleTextRestAfter(s.failures))
}

// titleTextRestAfter is the rest after a number of failures in a row.
func titleTextRestAfter(failures int) time.Duration {
	rest := titleTextRetry
	for n := 1; n < failures && rest < titleTextRestMax; n++ {
		rest *= 2
	}
	return min(rest, titleTextRestMax)
}

func (c *Catalog) titleTextAnswered() {
	s := &c.titleText
	s.mu.Lock()
	s.failures, s.unusable, s.restUntil = 0, 0, time.Time{}
	s.mu.Unlock()
}

// errTitleTextSkipped reports a request whose failure was about its title.
// The title is passed over; the caller goes on to the next.
var errTitleTextSkipped = errors.New("unusable reply for this title")

// titleTextUnusableReply reports a failure that can concern one title alone:
// TMDB answered, with a server error or a client error for this id, or with
// a body that cannot be read. A refused key, a spent limit and a failed
// connection concern every title. The ratings task draws the same line.
func titleTextUnusableReply(err error) bool {
	var status *tmdb.HTTPError
	if errors.As(err, &status) {
		switch status.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
			return false
		}
		return true
	}
	var syntax *json.SyntaxError
	var kind *json.UnmarshalTypeError
	return errors.Is(err, tmdb.ErrInvalidResponse) || errors.As(err, &syntax) || errors.As(err, &kind)
}

// titleTextPassedOver notes an unusable reply for job and reports whether
// the job is passed over. It is not after too many in a row: then TMDB is
// taken to be failing, which the caller treats as a refusal.
func (c *Catalog) titleTextPassedOver(job titleTextJob) bool {
	s := &c.titleText
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unusable++
	if s.unusable >= titleTextUnusable {
		return false
	}
	if s.skipped == nil {
		s.skipped = map[titleTextJob]time.Time{}
	}
	s.skipped[job] = c.now().Add(titleTextSkip)
	return true
}

// skippedLocked reports a job that is passed over for now. The caller holds
// the lock.
func (s *titleTextState) skippedLocked(job titleTextJob, now time.Time) bool {
	until, ok := s.skipped[job]
	if ok && !now.Before(until) {
		delete(s.skipped, job)
		return false
	}
	return ok
}

// withoutSkipped leaves out the films and shows that are passed over.
func (c *Catalog) withoutSkipped(keys []core.RatingKey) []core.RatingKey {
	s := &c.titleText
	now := c.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(keys, func(key core.RatingKey) bool { return s.skippedLocked(titleTextJob{key: key}, now) })
}

func (c *Catalog) skippedTitleTexts() int {
	s := &c.titleText
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.skipped)
}

// titleTextRest is what is left of the rest after a failure, zero for none.
func (c *Catalog) titleTextRest() time.Duration {
	s := &c.titleText
	s.mu.Lock()
	defer s.mu.Unlock()
	return max(0, s.restUntil.Sub(c.now()))
}

func titleTextJobFor(language string, key core.RatingKey) titleTextJob {
	switch key.Kind() {
	case core.KindSeason, core.KindEpisode:
		return titleTextJob{language, core.SeasonKey(key.TMDB(), key.Season())}
	}
	return titleTextJob{key: key}
}

// queueTitleTexts queues the keys whose text is missing or old. It never
// waits: the page being rendered shows the server's text.
func (c *Catalog) queueTitleTexts(language string, keys []core.RatingKey, stored map[core.RatingKey]storedTitleText) {
	s := &c.titleText
	s.init()
	now := c.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Before(s.restUntil) {
		// TMDB just refused. The titles are queued when they are shown
		// after the rest.
		return
	}
	for _, key := range keys {
		text, ok := stored[key]
		if !ok && key.Kind() == core.KindEpisode {
			// TMDB may list fewer episodes than the server does. The season's
			// own row says when it was last asked.
			text, ok = stored[core.SeasonKey(key.TMDB(), key.Season())]
		}
		if ok {
			limit := titleTextStale
			part := key.Kind() == core.KindSeason || key.Kind() == core.KindEpisode
			if part && text.Summary == "" {
				limit = titleTextNewStale
			}
			if now.Sub(time.Unix(text.checked, 0)) < limit {
				continue
			}
		}
		job := titleTextJobFor(language, key)
		if s.pending[job] || s.skippedLocked(job, now) {
			continue
		}
		select {
		case s.queue <- job:
			s.pending[job] = true
		default:
			return
		}
	}
}

// RunTitleTexts fetches queued translations until ctx ends.
func (c *Catalog) RunTitleTexts(ctx context.Context) {
	s := &c.titleText
	s.init()
	ctx = tmdb.Background(store.WithBackgroundDB(ctx))
	for _, language := range c.viewerLanguages(ctx) {
		c.GenreNames(language)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-s.queue:
			// A rest the fill began holds the queue too.
			for rest := c.titleTextRest(); rest > 0; rest = c.titleTextRest() {
				if !sleepCtx(ctx, rest) {
					return
				}
			}
			if !sleepCtx(ctx, c.titleTextStep(ctx, job)) {
				return
			}
		}
	}
}

// titleTextStep fetches one queued job and returns how long the queue waits
// before the next: the rest after a failure, else nothing.
func (c *Catalog) titleTextStep(ctx context.Context, job titleTextJob) time.Duration {
	s := &c.titleText
	err := c.fetchTitleText(ctx, job)
	s.mu.Lock()
	delete(s.pending, job)
	s.mu.Unlock()
	if err != nil && ctx.Err() == nil && !errors.Is(err, errTitleTextSkipped) {
		c.log.Debug("catalog: viewer language text", "key", int64(job.key), "err", err)
	}
	return c.titleTextRest()
}

func (c *Catalog) titleTextPause() time.Duration {
	if c.titleText.gap > 0 {
		return c.titleText.gap
	}
	return titleTextGap
}

func (c *Catalog) titleTextBackfillLoop(ctx context.Context) {
	c.titleText.init()
	for ctx.Err() == nil {
		timer := time.NewTimer(c.titleTextBackfillWait(ctx))
		select {
		case <-ctx.Done():
		case <-timer.C:
		case <-c.titleText.wake:
		}
		timer.Stop()
	}
}

// titleTextBackfillWait runs one pass of the fill when it may, and returns
// how long the loop waits before the next.
func (c *Catalog) titleTextBackfillWait(ctx context.Context) time.Duration {
	switch {
	case !c.TMDBConfigured():
		return titleTextIdle
	case c.syncing.Load():
		return titleTextRetry
	}
	if hold := c.titleTextHold(); hold > 0 {
		return hold
	}
	fetched, err := c.backfillTitleTexts(ctx)
	held := errors.Is(err, errTitleTextHeld)
	if err != nil && !held && ctx.Err() == nil {
		// A failed request began a rest; a failed write is tried again soon.
		wait := max(c.titleTextRest(), titleTextRetry)
		c.log.Warn("catalog: titles in viewers' languages", "fetched", fetched, "retry_in", wait, "err", err)
		return wait
	}
	if fetched > 0 {
		c.log.Info("catalog: titles in viewers' languages", "fetched", fetched)
	}
	switch {
	case held:
		// Somebody began to watch, or the queue was refused.
		return max(c.titleTextHold(), titleTextRetry)
	case fetched > 0:
		return 0
	}
	return titleTextIdle
}

// backfillTitleTexts fetches one bounded pass and reports how many titles it
// asked TMDB for. Zero means nothing is left. It stops with errTitleTextHeld
// when it has to wait (titleTextHold), having stored what it fetched.
func (c *Catalog) backfillTitleTexts(ctx context.Context) (int, error) {
	fetched := 0
	for _, language := range c.viewerLanguages(ctx) {
		// Titles passed over still have no row: read past them.
		keys, err := c.missingTitleTexts(ctx, language, titleTextPass+c.skippedTitleTexts())
		if err != nil {
			return fetched, err
		}
		keys = c.withoutSkipped(keys)
		keys = keys[:min(len(keys), titleTextPass)]
		// Store in batches: each one that changes text drops cached pages.
		for batch := range slices.Chunk(keys, titleTextStore) {
			var rows []titleTextRow
			var stop error
			for _, key := range batch {
				if c.titleTextHold() > 0 {
					stop = errTitleTextHeld
					break
				}
				got, err := c.readTitleText(ctx, titleTextJob{key: key})
				if errors.Is(err, errTitleTextSkipped) {
					fetched++ // asked; the pass goes on behind it
					continue
				}
				if err != nil {
					stop = err
					break
				}
				rows = append(rows, got...)
				fetched++
			}
			if err := errors.Join(c.storeTitleTexts(ctx, rows), ctx.Err()); err != nil {
				return fetched, err
			}
			if stop != nil {
				return fetched, stop
			}
		}
	}
	return fetched, nil
}

// titleTextRoots is the SQL for column holding the key of a film or a show
// TMDB text can belong to, as hasTitleText decides it: of TMDB's own id, not
// one the server allocated or a plugin's. In the statement, it leaves such
// keys out before the LIMIT, so they cannot take up a whole pass.
func titleTextRoots(column string) (string, []any) {
	movie, show := int64(core.MovieKey(0)), int64(core.ShowKey(0))
	return "((" + column + ">? AND " + column + "<=?) OR (" + column + ">? AND " + column + "<=?))",
		[]any{movie, movie + core.AllocatedTitleBase, show, show + core.AllocatedTitleBase}
}

// missingTitleTexts lists films and shows without a row in language: those
// with local files or in a collection first, then the most popular.
func (c *Catalog) missingTitleTexts(ctx context.Context, language string, limit int) ([]core.RatingKey, error) {
	tables, err := existingTables(ctx, c.db, store.DialectOf(c.db))
	if err != nil {
		return nil, err
	}
	var sources []string
	if tables["local_files"] {
		sources = append(sources, `SELECT title_key AS key FROM local_files WHERE match_state='matched' AND title_key<>0`)
	}
	if tables["collections_members"] {
		sources = append(sources, `SELECT key FROM collections_members`)
	}
	db := store.WorkDB(ctx, c.db)
	var out []core.RatingKey
	seen := map[core.RatingKey]bool{}
	add := func(key core.RatingKey) {
		if hasTitleText(key) && !seen[key] && len(out) < limit {
			seen[key] = true
			out = append(out, key)
		}
	}
	roots, rootArgs := titleTextRoots("t.key")
	for _, source := range sources {
		if len(out) >= limit {
			return out, nil
		}
		keys, err := queryKeys(ctx, db, `SELECT t.key FROM catalog_titles t
			WHERE t.key IN (`+source+`) AND `+roots+` AND t.tmdb_id>0
			AND NOT EXISTS (SELECT 1 FROM title_text x WHERE x.language=? AND x.key=t.key)
			ORDER BY t.popularity DESC,t.key LIMIT ?`, append(slices.Clone(rootArgs), language, limit)...)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			add(key)
		}
	}
	if len(out) >= limit {
		return out, nil
	}
	// The most popular are chosen first and the missing among them after,
	// which keeps the cap a cap: the next pass does not move on to the
	// next 5000.
	popular, err := c.popularTitleTextKeys(ctx, db)
	if err != nil {
		return nil, err
	}
	for part := range slices.Chunk(popular, 400) {
		if len(out) >= limit {
			break
		}
		args := make([]any, 0, len(part)+1)
		args = append(args, language)
		for _, key := range part {
			args = append(args, int64(key))
		}
		stored, err := queryKeys(ctx, db, `SELECT key FROM title_text WHERE language=? AND key IN (`+marks(len(part))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for _, key := range part {
			if !slices.Contains(stored, key) {
				add(key)
			}
		}
	}
	return out, nil
}

// titleTextPopularSQL reads the most popular browsable titles of one type.
// A statement for both types has to sort the whole catalogue; with one type
// catalog_titles_popular (type, popularity, key) is already in this order.
// The second condition on the type is the index's own, which SQLite asks for
// by its letter.
func (c *Catalog) titleTextPopularSQL(kind core.MediaType) string {
	return `SELECT t.key,t.popularity FROM catalog_titles t` + c.indexedBy(titlePopularIndex) + `
		WHERE t.type='` + string(kind) + `' AND t.type IN ('movie','show') AND t.browsable=1 AND t.tmdb_id>0 ORDER BY t.popularity DESC,t.key LIMIT ?`
}

// popularTitleTextKeys is the films and shows fetched ahead of time, most
// popular first: titleTextPopular of both together.
func (c *Catalog) popularTitleTextKeys(ctx context.Context, db store.Querier) ([]core.RatingKey, error) {
	type ranked struct {
		key        core.RatingKey
		popularity float64
	}
	var all []ranked
	for _, kind := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		rows, err := db.QueryContext(ctx, c.titleTextPopularSQL(kind), titleTextPopular)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key int64
			var r ranked
			if err := rows.Scan(&key, &r.popularity); err != nil {
				rows.Close()
				return nil, err
			}
			// A key without TMDB text is left out here, before the cut.
			if r.key = core.RatingKey(key); hasTitleText(r.key) {
				all = append(all, r)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(all, func(a, b ranked) int {
		if a.popularity != b.popularity {
			return cmp.Compare(b.popularity, a.popularity)
		}
		return cmp.Compare(a.key, b.key)
	})
	out := make([]core.RatingKey, 0, min(len(all), titleTextPopular))
	for _, r := range all[:min(len(all), titleTextPopular)] {
		out = append(out, r.key)
	}
	return out, nil
}

func queryKeys(ctx context.Context, db store.Querier, query string, args ...any) ([]core.RatingKey, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var out []core.RatingKey
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, core.RatingKey(key))
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

var errTitleTextHeld = errors.New("the fill waits")

type seasonTextSource interface {
	SeasonDetailsInLanguage(ctx context.Context, tvID int64, season int, language string) (*tmdb.SeasonDetails, error)
}

func (c *Catalog) fetchTitleText(ctx context.Context, job titleTextJob) error {
	if job.key == 0 {
		return c.fetchGenreNames(ctx, job.language)
	}
	rows, err := c.readTitleText(ctx, job)
	if err != nil {
		return err
	}
	return c.storeTitleTexts(ctx, rows)
}

// readTitleText makes the one request of job. A title TMDB does not know is
// returned as untranslated, so it is not asked for again.
func (c *Catalog) readTitleText(ctx context.Context, job titleTextJob) ([]titleTextRow, error) {
	rows, err := c.requestTitleText(ctx, job)
	switch {
	case err == nil:
		c.titleTextAnswered()
	case ctx.Err() != nil:
	case titleTextUnusableReply(err) && c.titleTextPassedOver(job):
		c.log.Warn("catalog: text in a viewer's language", "key", int64(job.key), "language", job.language, "err", err)
		return nil, errTitleTextSkipped
	default:
		c.titleTextRefused()
	}
	return rows, err
}

func (c *Catalog) requestTitleText(ctx context.Context, job titleTextJob) ([]titleTextRow, error) {
	if !c.TMDBConfigured() {
		return nil, tmdb.ErrNoKey
	}
	if !c.titleTextTurn(ctx) {
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if job.key.Kind() == core.KindSeason {
		return c.readSeasonText(ctx, job)
	}
	languages := c.viewerLanguages(ctx)
	if len(languages) == 0 {
		return nil, nil
	}
	t, err := c.fetchSummary(ctx, job.key.Kind() == core.KindShow, job.key.TMDB())
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	rows := make([]titleTextRow, 0, len(languages))
	for _, language := range languages {
		row := titleTextRow{job.key, core.TitleText{Language: language}}
		for _, text := range t.Texts {
			if text.Language == language {
				row.TitleText = text
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (c *Catalog) readSeasonText(ctx context.Context, job titleTextJob) ([]titleTextRow, error) {
	client, ok := c.tmdb().(seasonTextSource)
	if !ok {
		return nil, nil
	}
	show, season := job.key.TMDB(), job.key.Season()
	d, err := client.SeasonDetailsInLanguage(ctx, show, season, job.language)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	rows := []titleTextRow{{job.key, core.TitleText{Language: job.language}}}
	if err == nil && d != nil {
		rows[0].Title, rows[0].Summary = d.Name, d.Overview
		for _, e := range d.Episodes {
			if e.SeasonNumber != season || !episodeKeyFits(e.SeasonNumber, e.EpisodeNumber) {
				continue
			}
			rows = append(rows, titleTextRow{core.EpisodeKey(show, season, e.EpisodeNumber),
				core.TitleText{Language: job.language, Title: e.Name, Summary: e.Overview}})
		}
	}
	return rows, nil
}

// storeTitleTexts writes fetched text. Search reads the names from here
// (title_text_search.go); catalog_alt_titles is left as TMDB filled it.
func (c *Catalog) storeTitleTexts(ctx context.Context, rows []titleTextRow) error {
	if len(rows) == 0 {
		return nil
	}
	var wrote titleTextWrite
	err := c.runWriteChunk(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		wrote, err = writeTitleTexts(ctx, tx, rows, c.now().Unix())
		return err
	})
	if err != nil || !wrote.text {
		return err
	}
	c.titleTextChanged(wrote.names)
	return nil
}
