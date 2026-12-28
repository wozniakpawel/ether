package catalog

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
)

// A viewer finds a film or show by the name they read. Search takes that
// name from title_text. Nothing is added to catalog_alt_titles: the resolver,
// the check that a file is the right film and the Usenet search read those
// names too, and a viewer's language must not change which release is taken.
//
// The names are kept in one small title index a language, of the names that
// differ from the stored ones. A search asks only the index of the language
// its viewer reads, so nobody is shown a title for a name they cannot see,
// and a viewer who reads the server's language asks none. Both searches use
// it: the title index's answer takes its keys (addTranslatedKeys) and the
// stored search takes its titles as live rows, as it takes a provider's
// answer (translatedSearchRoots).
//
// A search never reads the names itself. When the name of a film or show
// changed, or the languages viewers read did, the next search starts one read
// in the background and answers from the index it has. The read goes through
// title_text in short statements, and reads are spaced by ten times what the
// last one took, so a long fill does not keep one running.
type translatedNames struct {
	mu        sync.Mutex
	indexes   map[string]*titleIndex // by language; replaced, never written
	languages string                 // the languages of indexes
	stale     bool                   // a name changed since the last read began
	reading   chan struct{}          // closed when the running read ends
	next      time.Time              // no read starts before
}

const (
	// translatedNameChunk is the rows of title_text one statement reads.
	translatedNameChunk = 2000
	// translatedNameRefresh is the least time between two reads.
	translatedNameRefresh = 15 * time.Second
)

// translatedNameRange holds the keys of every film and show.
var translatedNameRange = [2]int64{int64(core.MovieKey(0)), int64(core.SeasonKey(0, 0))}

// SetViewerLanguage names the language the viewer of a request reads titles
// in beyond the server's: "" for the server's own, and for no viewer.
func (c *Catalog) SetViewerLanguage(language func(context.Context) string) {
	c.titleText.language.Store(&language)
}

func (c *Catalog) viewerLanguage(ctx context.Context) string {
	if fn := c.titleText.language.Load(); fn != nil && *fn != nil {
		return (*fn)(ctx)
	}
	return ""
}

// translatedNamesChanged makes the next search read the names again.
func (c *Catalog) translatedNamesChanged() {
	s := &c.titleText.names
	s.mu.Lock()
	s.stale = true
	s.mu.Unlock()
}

// translatedNameIndex returns the index of the names in language, or nil
// while there is none. It never waits: an index that is out of date answers,
// and a read in the background brings the next one.
func (c *Catalog) translatedNameIndex(ctx context.Context, language string) *titleIndex {
	s := &c.titleText.names
	languages := strings.Join(c.viewerLanguages(ctx), ",")
	s.mu.Lock()
	ix := s.indexes[language]
	current := s.indexes != nil && !s.stale && s.languages == languages
	s.mu.Unlock()
	if !current {
		c.readTranslatedNames(false)
	}
	return ix
}

// readTranslatedNames starts a read of the names in the background unless one
// runs, and returns the channel that closes when it ends; nil when none could
// start. now starts it before the pause after the last read is over.
func (c *Catalog) readTranslatedNames(now bool) <-chan struct{} {
	s := &c.titleText.names
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reading != nil {
		return s.reading
	}
	if !now && c.now().Before(s.next) || !c.beginBackground() {
		return nil
	}
	done := make(chan struct{})
	s.reading, s.stale = done, false
	go func() {
		defer c.background.Done()
		// No request owns this read: one that is cancelled does not end it.
		ctx, cancel := context.WithTimeout(store.WithBackgroundDB(context.Background()), searchIndexBuildTimeout)
		defer cancel()
		started := time.Now()
		languages := c.viewerLanguages(ctx)
		indexes, err := c.loadTranslatedNames(ctx, languages)
		took := time.Since(started)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.reading = nil
		s.next = c.now().Add(max(translatedNameRefresh, 10*took))
		if err != nil {
			s.stale = true
			c.log.Warn("catalog: read names in viewers' languages", "err", err)
		} else {
			s.indexes, s.languages = indexes, strings.Join(languages, ",")
		}
		close(done)
	}()
	return done
}

// awaitTranslatedNames reads the names now if they are out of date and waits
// for the read, for a caller that needs a complete search (PrepareSearch).
func (c *Catalog) awaitTranslatedNames(ctx context.Context) {
	s := &c.titleText.names
	languages := strings.Join(c.viewerLanguages(ctx), ",")
	// Twice: a read that was already running may have begun before the
	// last change.
	for range 2 {
		s.mu.Lock()
		current := s.indexes != nil && !s.stale && s.languages == languages && s.reading == nil
		s.mu.Unlock()
		if current {
			return
		}
		done := c.readTranslatedNames(true)
		if done == nil {
			return
		}
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
	}
}

// loadTranslatedNames builds one index a language. It walks title_text in key
// order, translatedNameChunk rows a statement, and never holds one statement
// over the whole table.
func (c *Catalog) loadTranslatedNames(ctx context.Context, languages []string) (map[string]*titleIndex, error) {
	indexes := make(map[string]*titleIndex, len(languages))
	db := store.WorkDB(ctx, c.db)
	for _, language := range languages {
		var records []*searchRecord
		for after := translatedNameRange[0]; ; {
			rows, err := db.QueryContext(ctx, `SELECT x.key,x.title,t.type,t.title,t.original_title,t.adult,t.popularity,t.vote_count,t.year,
				CASE WHEN `+searchWithoutAlias("x.key")+` THEN 0 ELSE 1 END
				FROM title_text x JOIN catalog_titles t ON t.key=x.key
				WHERE x.language=? AND x.key>? AND x.key<? ORDER BY x.key LIMIT ?`,
				language, after, translatedNameRange[1], translatedNameChunk)
			if err != nil {
				return nil, err
			}
			read := 0
			for rows.Next() {
				r := &searchRecord{}
				var name, kind, title, original string
				var adult, alias bool
				if err := rows.Scan(&r.key, &name, &kind, &title, &original, &adult, &r.pop, &r.votes, &r.year, &alias); err != nil {
					rows.Close()
					return nil, err
				}
				read++
				after = r.key
				// A name the stored search already finds needs no entry.
				if name == "" || name == title || name == original || adult || alias {
					continue
				}
				switch kind {
				case string(core.TypeMovie):
				case string(core.TypeShow):
					r.kind = titleKindShow
				default:
					continue
				}
				r.names = []string{name}
				records = append(records, r)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
			if read < translatedNameChunk {
				break
			}
			// Release the connection between chunks and leave time for live reads.
			if !schedule.Wait(ctx, time.Now, 5*time.Millisecond) {
				return nil, ctx.Err()
			}
		}
		ix, err := buildTitleSnapshot(ctx, records, true)
		if err != nil {
			return nil, err
		}
		indexes[language] = ix
	}
	return indexes, nil
}

// translatedSearchKeys is the films and shows that q names in the language
// the viewer of ctx reads, best first, scored as a match on another name of
// the title. A name typed in full is reported as the exact name.
func (c *Catalog) translatedSearchKeys(ctx context.Context, q searchQuery, wantMovie, wantShow bool, n int) ([]core.RatingKey, map[core.RatingKey]float64, map[core.RatingKey]string) {
	language := c.viewerLanguage(ctx)
	if language == "" {
		return nil, nil, nil
	}
	ix := c.translatedNameIndex(ctx, language)
	if ix == nil || len(ix.keys) == 0 {
		return nil, nil, nil
	}
	// As the title index does for names the library holds.
	q.literalSequels = true
	if q.yearless != nil {
		yearless := *q.yearless
		yearless.literalSequels = true
		q.yearless = &yearless
	}
	hits := ix.search(q, wantMovie, wantShow, n)
	keys := make([]core.RatingKey, 0, len(hits))
	scores := make(map[core.RatingKey]float64, len(hits))
	exact := make(map[core.RatingKey]string)
	for _, h := range hits {
		key := core.RatingKey(ix.keys[h.title])
		keys = append(keys, key)
		scores[key] = altNameScore(h.score-h.prior()) + h.prior()
		if h.exactName != "" {
			exact[key] = h.exactName
		}
	}
	return keys, scores, exact
}

// addTranslatedKeys adds those titles to the title index's answer and keeps
// it in the order of its scores. It reports whether it added or raised any.
func (c *Catalog) addTranslatedKeys(ctx context.Context, q searchQuery, wantMovie, wantShow bool, n int, keys []core.RatingKey, scores map[core.RatingKey]float64, exact map[core.RatingKey]string) ([]core.RatingKey, bool) {
	found, foundScores, foundExact := c.translatedSearchKeys(ctx, q, wantMovie, wantShow, n)
	changed := false
	for _, key := range found {
		old, known := scores[key]
		if known && old >= foundScores[key] {
			continue
		}
		if !known {
			keys = append(keys, key)
		}
		scores[key], changed = foundScores[key], true
		if name := foundExact[key]; name != "" {
			exact[key] = name
		}
	}
	if changed {
		sort.SliceStable(keys, func(i, j int) bool { return scores[keys[i]] > scores[keys[j]] })
	}
	return keys, changed
}

// translatedSearchRoots is translatedSearchKeys as title rows, for the stored
// search. A failed read leaves them out: the search answers without them.
func (c *Catalog) translatedSearchRoots(ctx context.Context, q searchQuery, wantMovie, wantShow bool, n int) []core.Title {
	keys, scores, exact := c.translatedSearchKeys(ctx, q, wantMovie, wantShow, n)
	if len(keys) == 0 {
		return nil
	}
	rows, err := c.searchCandidateRows(ctx, keys, true, true)
	if err != nil {
		c.log.Debug("catalog: titles found by a translated name", "err", err)
		return nil
	}
	for i := range rows {
		rows[i].SearchScore, rows[i].SearchExactName = scores[rows[i].Key], exact[rows[i].Key]
	}
	return slices.Clip(rows)
}
