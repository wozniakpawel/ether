package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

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
const (
	titleTextQueue    = 512
	titleTextGap      = 250 * time.Millisecond // at most four requests a second
	titleTextPopular  = 5000                   // films and shows fetched ahead per language
	titleTextPass     = 200
	titleTextStore    = 50
	titleTextIdle     = time.Hour
	titleTextRetry    = time.Minute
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

	once    sync.Once
	queue   chan titleTextJob
	wake    chan struct{}
	mu      sync.Mutex
	pending map[titleTextJob]bool
	genres  map[string]genreText
}

func (s *titleTextState) init() {
	s.once.Do(func() {
		s.queue = make(chan titleTextJob, titleTextQueue)
		s.wake = make(chan struct{}, 1)
		s.pending = map[titleTextJob]bool{}
		s.genres = map[string]genreText{}
	})
}

// WakeTitleTexts starts a backfill pass, for a language just chosen.
func (c *Catalog) WakeTitleTexts() {
	c.titleText.init()
	select {
	case c.titleText.wake <- struct{}{}:
	default:
	}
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
		if s.pending[job] {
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
			err := c.fetchTitleText(ctx, job)
			s.mu.Lock()
			delete(s.pending, job)
			s.mu.Unlock()
			if err != nil && ctx.Err() == nil {
				c.log.Debug("catalog: viewer language text", "key", int64(job.key), "err", err)
			}
			if !sleepCtx(ctx, c.titleTextPause()) {
				return
			}
		}
	}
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
		wait := titleTextIdle
		if c.TMDBConfigured() && !c.syncing.Load() {
			fetched, err := c.backfillTitleTexts(ctx)
			switch {
			case err != nil && ctx.Err() == nil:
				c.log.Warn("catalog: titles in viewers' languages", "fetched", fetched, "err", err)
				wait = titleTextRetry
			case fetched > 0:
				c.log.Info("catalog: titles in viewers' languages", "fetched", fetched)
				wait = 0
			}
		} else if c.syncing.Load() {
			wait = titleTextRetry
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-timer.C:
		case <-c.titleText.wake:
		}
		timer.Stop()
	}
}

// backfillTitleTexts fetches one bounded pass and reports how many titles it
// asked TMDB for. Zero means nothing is left.
func (c *Catalog) backfillTitleTexts(ctx context.Context) (int, error) {
	fetched := 0
	for _, language := range c.viewerLanguages(ctx) {
		keys, err := c.missingTitleTexts(ctx, language, titleTextPass)
		if err != nil {
			return fetched, err
		}
		// Store in batches: each one that changes text drops cached pages.
		for batch := range slices.Chunk(keys, titleTextStore) {
			var rows []titleTextRow
			var stop error
			for _, key := range batch {
				got, err := c.readTitleText(ctx, titleTextJob{key: key})
				if err != nil {
					stop = err
					break
				}
				rows = append(rows, got...)
				fetched++
				if !sleepCtx(ctx, c.titleTextPause()) {
					break
				}
			}
			if err := errors.Join(stop, c.storeTitleTexts(ctx, rows), ctx.Err()); err != nil {
				return fetched, err
			}
		}
	}
	return fetched, nil
}

// missingTitleTexts lists films and shows without a row in language.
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
	// Selecting the most popular first, then the missing among them, is what
	// keeps the cap a cap: the next pass does not move on to the next 5000.
	sources = append(sources, fmt.Sprintf(`SELECT key FROM (SELECT key FROM catalog_titles
		WHERE browsable=1 AND type IN ('movie','show') AND tmdb_id>0 ORDER BY popularity DESC,key LIMIT %d) p`, titleTextPopular))
	var out []core.RatingKey
	for _, source := range sources {
		if len(out) >= limit {
			break
		}
		rows, err := store.WorkDB(ctx, c.db).QueryContext(ctx, `SELECT t.key FROM catalog_titles t
			WHERE t.key IN (`+source+`) AND t.type IN ('movie','show') AND t.tmdb_id>0
			AND NOT EXISTS (SELECT 1 FROM title_text x WHERE x.language=? AND x.key=t.key)
			ORDER BY t.popularity DESC,t.key LIMIT ?`, language, limit)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key int64
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return nil, err
			}
			if k := core.RatingKey(key); hasTitleText(k) && !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
		err = errors.Join(rows.Err(), rows.Close())
		if err != nil {
			return nil, err
		}
	}
	return out[:min(len(out), limit)], nil
}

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
	if !c.TMDBConfigured() {
		return nil, tmdb.ErrNoKey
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

// storeTitleTexts writes fetched text and makes the translated name of a film
// or show searchable beside its other names.
func (c *Catalog) storeTitleTexts(ctx context.Context, rows []titleTextRow) error {
	if len(rows) == 0 {
		return nil
	}
	var changed bool
	var names int64
	err := c.runWriteChunk(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		names = 0
		if changed, err = writeTitleTexts(ctx, tx, rows, c.now().Unix()); err != nil {
			return err
		}
		for _, row := range rows {
			if kind := row.key.Kind(); row.Title == "" || (kind != core.KindMovie && kind != core.KindShow) {
				continue
			}
			result, err := tx.ExecContext(ctx, `INSERT INTO catalog_alt_titles(key,title)
				SELECT key,CAST(? AS TEXT) FROM catalog_titles WHERE key=? AND title<>? AND original_title<>?
				ON CONFLICT(key,title) DO NOTHING`, row.Title, int64(row.key), row.Title, row.Title)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			names += n
		}
		return nil
	})
	if err != nil {
		return err
	}
	if names > 0 {
		c.writeGen.Add(1) // the search index reads the new names
	}
	if changed {
		c.titleText.gen.Add(1)
	}
	return nil
}
