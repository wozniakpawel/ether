package livetv

import (
	"container/heap"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// The maximum duration lets the start-time index seek directly to the
	// earliest possible overlap, including long airings crossing the window.
	store.Register("livetv", 42, `CREATE INDEX livetv_programmes_duration
		ON livetv_programmes(source_id, channel_id, (end_ms - start_ms) DESC);`)
}

const (
	guideScanFirstPage    = 16
	guideScanNextPage     = 128
	guideScanChannelBatch = 2048
)

type guideScanRow struct {
	Programme
	order   int
	startMS int64
}

// ScanGuide visits authorized programmes in start-time and lineup order.
// The caller supplies the viewer's permitted lineup. The scan retains a
// bounded provider batch and one head per virtual schedule.
func (s *Service) ScanGuide(ctx context.Context, u *core.User, channels []Channel, from, until, minStart time.Time, partialVirtual bool, visit func(Programme) error) error {
	if len(channels) == 0 {
		return nil
	}
	ctx, _, err := s.withPolicy(ctx, u)
	if err != nil {
		return err
	}
	var ready map[string]bool
	if partialVirtual {
		ctx, ready, err = s.withWarmVirtual(ctx, channels)
	} else {
		ctx, err = s.withVirtualGuide(ctx, channels)
	}
	if err != nil {
		return err
	}
	virtual := &virtualGuideHeads{}
	keys := make([][2]string, len(channels))
	hasProvider := false
	for n, c := range channels {
		if !s.audienceAllowed(ctx, u, c) {
			continue
		}
		if c.Kind == "virtual" {
			if partialVirtual && !ready[c.ID] {
				continue
			}
			next, err := s.virtualGuideScan(ctx, c, u, from, until, partialVirtual)
			if err != nil {
				return err
			}
			if p, ok := next(); ok {
				heap.Push(virtual, virtualGuideHead{guideScanRow{Programme: p, order: n}, next})
			}
		} else if c.GuideID != "" {
			keys[n] = [2]string{guideSource(c), c.GuideID}
			hasProvider = true
		}
	}
	policy := newSearchPolicyCache(s)
	var pending []guideScanRow
	flush := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var keys []core.RatingKey
		for _, row := range pending {
			if row.policyTag == nil && row.Item.Key != 0 {
				keys = append(keys, row.Item.Key)
			}
		}
		if err := policy.preload(ctx, keys); err != nil {
			return err
		}
		for _, row := range pending {
			c := channels[row.order]
			var allowed bool
			_, hasStoredTitle := policy.rows[row.Item.Key]
			if row.policyTag != nil || row.Item.Key != 0 && !hasStoredTitle {
				allowed = s.allowedProgramme(ctx, u, c, &row.Programme)
			} else if s.Enabled() {
				allowed = s.allowedProgrammeWithLookup(ctx, u, c, &row.Programme, policy.lookup(c))
			}
			if allowed {
				if err := visit(row.Programme); err != nil {
					return err
				}
			}
		}
		pending = pending[:0]
		return nil
	}
	emit := func(row guideScanRow) error {
		if policy.batch == nil || core.LiveApp(ctx) != "vela" {
			if err := ctx.Err(); err != nil {
				return err
			}
			if s.allowedProgramme(ctx, u, channels[row.order], &row.Programme) {
				return visit(row.Programme)
			}
			return nil
		}
		pending = append(pending, row)
		if len(pending) == guideScanNextPage {
			return flush()
		}
		return nil
	}
	emitVirtual := func() error {
		head := (*virtual)[0]
		if err := emit(head.guideScanRow); err != nil {
			return err
		}
		if p, ok := head.next(); ok {
			(*virtual)[0].Programme = p
			heap.Fix(virtual, 0)
		} else {
			heap.Pop(virtual)
		}
		return nil
	}
	if hasProvider {
		err := s.scanProviderGuide(ctx, channels, keys, from, until, minStart, func(row guideScanRow) error {
			for virtual.Len() > 0 && guideScanLess((*virtual)[0].guideScanRow, row) {
				if err := emitVirtual(); err != nil {
					return err
				}
			}
			return emit(row)
		})
		if err != nil {
			return err
		}
	}
	for virtual.Len() > 0 {
		if err := emitVirtual(); err != nil {
			return err
		}
	}
	return flush()
}

func (s *Service) scanProviderGuide(ctx context.Context, channels []Channel, keys [][2]string, from, until, minStart time.Time, emit func(guideScanRow) error) error {
	heads := &virtualGuideHeads{}
	pages := make([][]guideScanRow, len(keys))
	full := make([]bool, len(keys))
	startCeiling := ceilMillis(until)
	startFloor := int64(-1 << 63)
	if !minStart.IsZero() {
		startFloor = minStart.UnixMilli()
	}
	push := func(pos int, page []guideScanRow, limit int) {
		if len(page) == 0 {
			return
		}
		pages[pos] = page
		full[pos] = len(page) == limit
		heap.Push(heads, virtualGuideHead{guideScanRow: page[0]})
	}
	decode := func(pos int, startMS int64, raw []byte) (guideScanRow, error) {
		row := guideScanRow{order: pos, startMS: startMS}
		if err := decodeAiring(raw, &row.Programme); err != nil {
			return row, err
		}
		row.ChannelID = channels[pos].ID
		row.guideArtworkSource = keys[pos][0]
		row.ID = fmt.Sprintf("%s-%d", row.ChannelID, row.Start.UnixMilli())
		return row, nil
	}

	dialect := store.DialectOf(s.o.DB)
	set := `SELECT CAST(key AS INTEGER), json_extract(value, '$[0]'), json_extract(value, '$[1]') FROM json_each(?)`
	aggregate := `json_group_array(json_array(start_ms,json(data)) ORDER BY start_ms)`
	if dialect == store.Postgres {
		set = `SELECT ordinality-1, value->>0, value->>1 FROM json_array_elements(CAST(? AS json)) WITH ORDINALITY`
		aggregate = `json_agg(json_build_array(start_ms,CAST(data AS json)) ORDER BY start_ms)`
	}
	form, err := s.guideForm(ctx)
	if err != nil {
		return err
	}
	firstQuery := `WITH selected(pos,source,guide) AS (` + set + `)
		SELECT pos, (SELECT ` + aggregate + ` FROM (
			SELECT p.start_ms,` + form.data() + ` AS data FROM ` + form.rows("s.source", "s.guide") + `
				AND p.start_ms>=?2 AND p.start_ms<?3 AND ` + form.endsAfter("?4") + `
			ORDER BY p.start_ms LIMIT ?5
		) AS channel_page) FROM selected s WHERE s.guide<>''`
	loadFirst := func(chunk [][2]string, offset int) error {
		payload, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.o.DB), firstQuery, string(payload), startFloor, startCeiling, from.UnixMilli(), guideScanFirstPage)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var pos int
			var raw []byte
			if err := rows.Scan(&pos, &raw); err != nil {
				return err
			}
			if len(raw) == 0 {
				continue
			}
			var records [][2]json.RawMessage
			if err := json.Unmarshal(raw, &records); err != nil {
				return err
			}
			pos += offset
			page := make([]guideScanRow, 0, len(records))
			for _, record := range records {
				var startMS int64
				if err := json.Unmarshal(record[0], &startMS); err != nil {
					return err
				}
				row, err := decode(pos, startMS, record[1])
				if err != nil {
					return err
				}
				page = append(page, row)
			}
			push(pos, page, guideScanFirstPage)
		}
		return rows.Err()
	}
	for offset := 0; offset < len(keys); offset += guideScanChannelBatch {
		end := min(offset+guideScanChannelBatch, len(keys))
		if err := loadFirst(keys[offset:end], offset); err != nil {
			return err
		}
	}
	loadNext := func(pos int, after int64) error {
		rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.o.DB), `SELECT p.start_ms,`+form.data()+` FROM `+form.rows("?1", "?2")+`
			AND p.start_ms>?3 AND p.start_ms<?4 AND p.end_ms>?5
			ORDER BY p.start_ms LIMIT ?6`, keys[pos][0], keys[pos][1], after, startCeiling, from.UnixMilli(), guideScanNextPage)
		if err != nil {
			return err
		}
		defer rows.Close()
		var page []guideScanRow
		for rows.Next() {
			var startMS int64
			var raw []byte
			if err := rows.Scan(&startMS, &raw); err != nil {
				return err
			}
			row, err := decode(pos, startMS, raw)
			if err != nil {
				return err
			}
			page = append(page, row)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		push(pos, page, guideScanNextPage)
		return nil
	}
	for heads.Len() > 0 {
		head := heap.Pop(heads).(virtualGuideHead).guideScanRow
		if err := emit(head); err != nil {
			return err
		}
		page := pages[head.order]
		if len(page) > 1 {
			pages[head.order] = page[1:]
			heap.Push(heads, virtualGuideHead{guideScanRow: page[1]})
		} else {
			pages[head.order] = nil
			if full[head.order] {
				if err := loadNext(head.order, head.startMS); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *Service) virtualGuideScan(ctx context.Context, c Channel, u *core.User, from, until time.Time, partial bool) (func() (Programme, bool), error) {
	if c.Personal != nil {
		s.demandPersonalReadiness(c, u)
		var batch []Programme
		return func() (Programme, bool) {
			if len(batch) == 0 && from.Before(until) {
				batch, _ = s.personalProgrammesLimit(ctx, c, u, from, until, 32)
				batch = s.readyProgrammes(c, batch)
				if len(batch) < 32 {
					from = until
				} else {
					from = batch[len(batch)-1].End
				}
			}
			if len(batch) == 0 {
				return Programme{}, false
			}
			p := batch[0]
			batch = batch[1:]
			return p, true
		}, nil
	}
	if !partial {
		if err := s.checkVirtualWindow(c, from, until); err != nil {
			return nil, err
		}
	}
	s.virtualGuide.mu.RLock()
	entry := s.virtualGuide.entries[c.ID]
	s.virtualGuide.mu.RUnlock()
	var schedule *compactProgrammes
	if entry != nil {
		if from.Before(entry.from) {
			from = entry.from
		}
		if until.After(entry.until) {
			until = entry.until
		}
		if until.After(from) {
			schedule = entry.guide
		}
	}
	first, end := schedule.bounds(from, until)
	s.mu.Lock()
	s.demandReadinessLocked(c.ID, 24*time.Hour)
	s.mu.Unlock()
	return func() (Programme, bool) {
		if first == end {
			return Programme{}, false
		}
		p := schedule.programme(c.ID, first)
		first++
		s.mu.Lock()
		sub, ok := s.programmeSubs[programmeReadinessKey(p)]
		s.mu.Unlock()
		if ok {
			sub.End = p.End
			p = sub
		}
		return p, true
	}, nil
}

type virtualGuideHead struct {
	guideScanRow
	next func() (Programme, bool)
}

type virtualGuideHeads []virtualGuideHead

func guideScanLess(a, b guideScanRow) bool {
	if !a.Start.Equal(b.Start) {
		return a.Start.Before(b.Start)
	}
	return a.order < b.order
}

func (h virtualGuideHeads) Len() int { return len(h) }
func (h virtualGuideHeads) Less(i, j int) bool {
	return guideScanLess(h[i].guideScanRow, h[j].guideScanRow)
}
func (h virtualGuideHeads) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *virtualGuideHeads) Push(x any)   { *h = append(*h, x.(virtualGuideHead)) }
func (h *virtualGuideHeads) Pop() any {
	last := len(*h) - 1
	head := (*h)[last]
	(*h)[last] = virtualGuideHead{}
	*h = (*h)[:last]
	return head
}
