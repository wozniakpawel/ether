package catalog

import (
	"context"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// A viewer finds a film or show by the name they read. Search takes that
// name from title_text. Nothing is added to catalog_alt_titles: the resolver,
// the check that a file is the right film and the Usenet search read those
// names too, and a viewer's language must not change which release is taken.
//
//   - The title index reads the names beside each record's alternative titles
//     (readSearchRecords).
//   - The stored search has no rows for them. translatedSearchRoots finds the
//     titles in a small index of the translated names alone, and the page
//     takes them as live rows, as it takes a provider's answer.
//
// Only the languages viewers read now are searched, so a name stops matching
// when the last viewer leaves its language.
type translatedNames struct {
	mu        sync.Mutex
	ix        *titleIndex
	gen       uint64 // title text generation the index was read at
	languages string
	reading   bool // a search reads the names; the others use the index they have
}

// translatedNameRange holds the keys of every film and show.
var translatedNameRange = [2]int64{int64(core.MovieKey(0)), int64(core.SeasonKey(0, 0))}

// addTranslatedSearchNames gives records the names of their titles in
// viewers' languages. where selects the same keys the records were read by.
func (c *Catalog) addTranslatedSearchNames(ctx context.Context, byKey map[int64]*searchRecord, where string, args ...any) error {
	for _, language := range c.viewerLanguages(ctx) {
		rows, err := c.db.QueryContext(ctx, `SELECT key,title FROM title_text WHERE language=? AND title<>'' AND `+where+` ORDER BY key`,
			append([]any{language}, args...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var key int64
			var name string
			if err := rows.Scan(&key, &name); err != nil {
				rows.Close()
				return err
			}
			if r := byKey[key]; r != nil && len(r.names) < searchMaxNames {
				r.names = appendSearchName(r.names, name)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// noteTranslatedNames republishes the films and shows of rows in the title
// index, which reads their stored names again.
func (c *Catalog) noteTranslatedNames(ctx context.Context, rows []titleTextRow) {
	var titles []core.Title
	for _, row := range rows {
		switch row.key.Kind() {
		case core.KindMovie:
			titles = append(titles, core.Title{Key: row.key, Type: core.TypeMovie})
		case core.KindShow:
			titles = append(titles, core.Title{Key: row.key, Type: core.TypeShow})
		}
	}
	c.noteSearchWrites(ctx, titles)
}

// translatedNameIndex returns the index of films' and shows' names in the
// languages viewers read, or nil when there is none. After stored text or
// the set of languages changed, one search reads the names again, without
// the lock; searches that arrive meanwhile use the index from before.
func (c *Catalog) translatedNameIndex(ctx context.Context) (*titleIndex, error) {
	languages := c.viewerLanguages(ctx)
	if len(languages) == 0 {
		return nil, nil
	}
	s := &c.titleText.names
	gen, joined := c.titleText.gen.Load(), strings.Join(languages, ",")
	s.mu.Lock()
	if current := s.ix != nil && s.gen == gen && s.languages == joined; current || s.reading {
		defer s.mu.Unlock()
		if !current && s.languages != joined {
			return nil, nil // names of a language nobody reads any more
		}
		return s.ix, nil
	}
	s.reading = true
	s.mu.Unlock()
	ix, err := c.readTranslatedNames(ctx, languages)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reading = false
	if err != nil {
		return nil, err
	}
	s.ix, s.gen, s.languages = ix, gen, joined
	return ix, nil
}

func (c *Catalog) readTranslatedNames(ctx context.Context, languages []string) (*titleIndex, error) {
	var records []*searchRecord
	db := c.metadataReader(ctx)
	for _, language := range languages {
		rows, err := db.QueryContext(ctx, `SELECT x.key,t.type,x.title,t.popularity,t.vote_count,t.year
			FROM title_text x JOIN catalog_titles t ON t.key=x.key
			WHERE x.language=? AND x.key>? AND x.key<? AND x.title<>'' AND x.title<>t.title AND x.title<>t.original_title
			AND t.type IN ('movie','show') AND t.adult=0 AND `+searchWithoutAlias("t.key"),
			language, translatedNameRange[0], translatedNameRange[1])
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			r := &searchRecord{}
			var kind, name string
			if err := rows.Scan(&r.key, &kind, &name, &r.pop, &r.votes, &r.year); err != nil {
				rows.Close()
				return nil, err
			}
			if kind == string(core.TypeShow) {
				r.kind = titleKindShow
			}
			// One record a name: the first name of a record is scored as
			// the title, and none of these is.
			r.names = []string{name}
			records = append(records, r)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return buildTitleIndex(records), nil
}

// translatedSearchRoots is the stored films and shows that q names in a
// language a viewer reads, best first, scored as a match on another name of
// the title. A name typed in full is reported as the exact name.
func (c *Catalog) translatedSearchRoots(ctx context.Context, q searchQuery, wantMovie, wantShow bool, n int) ([]core.Title, error) {
	ix, err := c.translatedNameIndex(ctx)
	if err != nil || ix == nil || len(ix.keys) == 0 {
		return nil, err
	}
	// As the title index does for names the library holds.
	q.literalSequels = true
	if q.yearless != nil {
		yearless := *q.yearless
		yearless.literalSequels = true
		q.yearless = &yearless
	}
	var keys []core.RatingKey
	scores := map[core.RatingKey]float64{}
	exact := map[core.RatingKey]string{}
	for _, h := range ix.search(q, wantMovie, wantShow, n) {
		key := core.RatingKey(ix.keys[h.title])
		score := altNameScore(h.score-h.prior()) + h.prior()
		old, seen := scores[key]
		if !seen {
			keys = append(keys, key)
		}
		// The same title can match under its name in a second language.
		if !seen || score > old {
			scores[key], exact[key] = score, h.exactName
		}
	}
	rows, err := c.searchCandidateRows(ctx, keys, true, true)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].SearchScore, rows[i].SearchExactName = scores[rows[i].Key], exact[rows[i].Key]
	}
	return rows, nil
}
