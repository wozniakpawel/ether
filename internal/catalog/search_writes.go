package catalog

import (
	"context"
	"math"
	"math/bits"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// searchRecord is the stored input to either a full snapshot or an index of
// recent writes. The write index retains it for compaction.
type searchRecord struct {
	key       int64
	kind      uint8
	pop       float64
	votes     int
	year      int
	names     []string
	franchise string
}

func (c *Catalog) readSearchRecords(ctx context.Context, where string, args ...any) ([]*searchRecord, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT t.key, t.type, t.title, t.original_title, t.english_title,
		t.popularity, t.vote_count, t.year,
		CASE WHEN t.type='movie' AND t.collection_id>0 AND EXISTS (
			SELECT 1 FROM catalog_titles m WHERE m.collection_id=t.collection_id AND m.type='movie' AND m.adult=0
			LIMIT 1 OFFSET 1
		) THEN COALESCE(NULLIF(t.collection_name,''), (
			SELECT f.name FROM catalog_franchises f WHERE f.collection_id=t.collection_id AND f.member_count>=2
		), '') ELSE '' END
		FROM catalog_titles t WHERE t.type IN ('movie','show') AND t.adult=0 AND `+searchWithoutAlias("t.key")+` AND `+where, args...)
	if err != nil {
		return nil, err
	}
	var records []*searchRecord
	byKey := make(map[int64]*searchRecord)
	for rows.Next() {
		r := &searchRecord{}
		var kind, title, original, english string
		if err := rows.Scan(&r.key, &kind, &title, &original, &english, &r.pop, &r.votes, &r.year, &r.franchise); err != nil {
			rows.Close()
			return nil, err
		}
		if kind == string(core.TypeShow) {
			r.kind = titleKindShow
		}
		r.franchise = franchiseSearchName(r.franchise)
		r.names = searchNames(title, original, english, nil)
		records = append(records, r)
		byKey[r.key] = r
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(records) == 0 {
		return records, err
	}

	// Names in the languages viewers read come before the alternative
	// titles: they are what a viewer sees and types.
	if err := c.addTranslatedSearchNames(ctx, byKey, where, args...); err != nil {
		return nil, err
	}
	order := " ORDER BY key, title"
	if store.DialectOf(c.db) != store.Postgres {
		order = " ORDER BY rowid"
	}
	alts, err := c.db.QueryContext(ctx, `SELECT key, title FROM catalog_alt_titles WHERE `+where+order, args...)
	if err != nil {
		return nil, err
	}
	defer alts.Close()
	for alts.Next() {
		var key int64
		var title string
		if err := alts.Scan(&key, &title); err != nil {
			return nil, err
		}
		if r := byKey[key]; r != nil && len(r.names) < searchMaxNames {
			r.names = appendSearchName(r.names, title)
		}
	}
	return records, alts.Err()
}

func buildTitleIndex(records []*searchRecord) *titleIndex {
	ix, _ := buildTitleSnapshot(context.Background(), records, false)
	return ix
}

// Full builds can release input names as they go. Write segments still
// need their sorted records for compaction. A large catalogue takes many seconds
// without a word to the database, so ctx is asked in between: the server may be stopping.
func buildTitleSnapshot(ctx context.Context, records []*searchRecord, consume bool) (*titleIndex, error) {
	slices.SortFunc(records, func(a, b *searchRecord) int {
		if a.pop > b.pop || (a.pop == b.pop && a.key < b.key) {
			return -1
		}
		if a.key == b.key {
			return 0
		}
		return 1
	})
	ix := &titleIndex{}
	b := newTitleIndexBuilder()
	for i, r := range records {
		if i%256 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if consume {
			records[i] = nil
		}
		ix.keys = append(ix.keys, r.key)
		ix.kinds = append(ix.kinds, r.kind)
		ix.pops = append(ix.pops, float32(r.pop))
		ix.votes = append(ix.votes, uint32(max(0, r.votes)))
		ix.years = append(ix.years, uint16(max(0, min(r.year, math.MaxUint16))))
		b.add(r.names)
		b.addFranchise(r.franchise)
	}
	if err := b.finish(ctx, ix); err != nil {
		return nil, err
	}
	return ix, nil
}

type searchSegment struct {
	seq     uint64
	size    uint64 // writes represented, including overwritten rows
	ix      *titleIndex
	records []*searchRecord // the same order as ix.keys
	version []uint64        // publication sequence by record ordinal
}

// noteSearchWrites publishes a searchable replacement for each committed key.
// The DB can retain fields omitted by a summary write, so read stored names
// and collection membership instead of indexing the incoming payload.
func (c *Catalog) noteSearchWrites(ctx context.Context, titles []core.Title) {
	st := &c.searchIx
	st.freshWrite.Lock()
	defer st.freshWrite.Unlock()
	keys := make([]int64, 0, len(titles))
	for _, t := range titles {
		if t.Type == core.TypeMovie || t.Type == core.TypeShow {
			keys = append(keys, int64(t.Key))
		}
	}
	if len(keys) == 0 {
		return
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	st.mu.Lock()
	if st.ix.Load() == nil && st.building == nil {
		// People search also uses this membership before the first title
		// index exists. The initial build will read the committed rows.
		st.publishSearchKeys(keys, st.freshSeq+1)
		st.mu.Unlock()
		return
	}
	st.mu.Unlock()
	// The transaction already committed. A caller cancelling its request
	// must not cancel publication of the committed data.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), searchIndexBuildTimeout)
	defer cancel()
	var records []*searchRecord
	for part := range slices.Chunk(keys, 500) {
		args := make([]any, len(part))
		for i, key := range part {
			args[i] = key
		}
		rows, err := c.readSearchRecords(ctx, "key IN ("+placeholders(len(part))+")", args...)
		if err != nil {
			c.log.Warn("catalog: read title search updates", "err", err)
			return
		}
		records = append(records, rows...)
	}

	// Merge adjacent size classes like a binary carry. Each query consults
	// at most one index per bit of the write count, each with the same
	// bounded posting and scoring work as the main index. Readers can use
	// the previous segments throughout the merge.
	seq := st.freshSeq + 1
	size := uint64(len(keys))
	keep := len(st.fresh)
	replaced := make(map[int64]uint64, len(keys))
	for _, key := range keys {
		replaced[key] = seq
	}
	for keep > 0 {
		old := st.fresh[keep-1]
		if bits.Len64(old.size) > bits.Len64(size) {
			break
		}
		for i, r := range old.records {
			if replaced[r.key] == 0 && st.latest[r.key] == old.version[i] {
				records = append(records, r)
				replaced[r.key] = old.version[i]
			}
		}
		size += old.size
		keep--
	}
	ix := buildTitleIndex(records)
	segment := &searchSegment{seq: seq, size: size, ix: ix, records: records, version: make([]uint64, len(records))}
	for i, r := range records {
		segment.version[i] = replaced[r.key]
	}
	st.freshMu.Lock()
	defer st.freshMu.Unlock()
	st.recordSearchKeys(keys, seq)
	clear(st.fresh[keep:])
	st.fresh = append(st.fresh[:keep], segment)
}

func (st *searchIndexState) publishSearchKeys(keys []int64, seq uint64) {
	st.freshMu.Lock()
	defer st.freshMu.Unlock()
	st.recordSearchKeys(keys, seq)
}

// recordSearchKeys marks versions while freshMu is held.
func (st *searchIndexState) recordSearchKeys(keys []int64, seq uint64) {
	st.freshSeq = seq
	if st.latest == nil {
		st.latest = make(map[int64]uint64)
	}
	for _, key := range keys {
		st.latest[key] = seq
	}
}

// searchKeys ranks the snapshot and its updates in one result list.
func (c *Catalog) searchKeys(q searchQuery, wantMovie, wantShow bool, n int, scoped bool) ([]core.RatingKey, map[core.RatingKey]float64, map[core.RatingKey]string) {
	keys, scores, exact, _ := c.searchIx.searchKeyRanks(q, wantMovie, wantShow, n, scoped, nil)
	return keys, scores, exact
}

func (st *searchIndexState) searchKeyRanks(q searchQuery, wantMovie, wantShow bool, n int, scoped bool, names func(core.Title) TitleNameRank) ([]core.RatingKey, map[core.RatingKey]float64, map[core.RatingKey]string, bool) {
	st.freshMu.RLock()
	defer st.freshMu.RUnlock()
	ix := st.ix.Load()
	hits := st.rankedLexiconHits(ix, q, wantMovie, wantShow, n, names != nil)
	baseVisible := func(t uint32) bool { return st.latest[ix.keys[t]] == 0 }
	segmentVisible := func(segment *searchSegment, t uint32) bool {
		return st.latest[segment.ix.keys[t]] == segment.version[t]
	}
	scores := make(map[core.RatingKey]float64, len(hits))
	exact := make(map[core.RatingKey]string)
	keys := make([]core.RatingKey, 0, len(hits))
	requiresTitleRows := false
	for _, h := range hits {
		k := core.RatingKey(h.ix.keys[h.title])
		scores[k] = h.score
		keys = append(keys, k)
		if h.exactName != "" {
			exact[k] = h.exactName
		}
		if names != nil && !requiresTitleRows &&
			names(core.Title{SearchExactName: h.exactName}) != ExactTitleName {
			// The page query can promote an exact name the index reports.
			// Other name promotions still need the title facts used by the
			// ordinary ranking path.
			for i := h.ix.nameAt[h.title]; i < h.ix.nameAt[h.title+1]; i++ {
				if names(core.Title{Title: h.ix.name(i), Year: int(h.ix.years[h.title])}) != UnmatchedTitleName {
					requiresTitleRows = true
					break
				}
			}
		}
	}
	if scoped {
		limit := len(keys) + searchMaxCandidates
		keys = ix.appendSubstringKeys(q, wantMovie, wantShow, keys, scores, baseVisible, limit)
		for _, segment := range st.fresh {
			keys = segment.ix.appendSubstringKeys(q, wantMovie, wantShow, keys, scores, func(t uint32) bool {
				return segmentVisible(segment, t)
			}, limit)
		}
	}
	return keys, scores, exact, requiresTitleRows
}

// rankedLexiconHits reads an already-published lexicon and its write
// segments. The caller holds freshMu for the lifetime of this lookup.
func (st *searchIndexState) rankedLexiconHits(ix *titleIndex, q searchQuery, wantMovie, wantShow bool, n int, all bool) []indexHit {
	// Local matching requires literal sequel terms. Providers may know
	// aliases absent from the lexicon.
	q.literalSequels = true
	if q.yearless != nil {
		yearless := *q.yearless
		yearless.literalSequels = true
		q.yearless = &yearless
	}
	gather := func(query searchQuery) []indexHit {
		hits := ix.titleHits(query, wantMovie, wantShow, func(t uint32) bool {
			return st.latest[ix.keys[t]] == 0
		})
		for _, segment := range st.fresh {
			hits = append(hits, segment.ix.titleHits(query, wantMovie, wantShow, func(t uint32) bool {
				return st.latest[segment.ix.keys[t]] == segment.version[t]
			})...)
		}
		return hits
	}
	if all {
		return rankAllTitleHits(q, gather)
	}
	return rankTitleHits(q, n, gather)
}
