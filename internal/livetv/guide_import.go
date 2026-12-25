package livetv

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// A source refresh writes only what changed, into the one guide a source has:
// a second guide beside it would double what is stored, and a refresh that
// comes before the last one is cleaned up would add a third. Re-importing an
// unchanged guide rewrites no row, so it costs no WAL or write-gate time.
// A guide that changed advances the viewer-policy epoch once, at the end: a
// rating or a genre can decide what a viewer may watch, but each advance has
// every viewer's Home built again.

// importWrites counts what one import wrote.
type importWrites struct {
	ProgrammesWritten, ProgrammesDeleted, ProgrammesKept int
	ChannelsWritten, ChannelsDeleted                     int
	GuideChannelsWritten, GuideChannelsDeleted           int

	figures       sourceFigures // of the guide as it is stored then
	guideChannels int           // with programmes
}

func (w importWrites) changed() bool {
	return w.ProgrammesWritten+w.ProgrammesDeleted+w.ChannelsWritten+w.ChannelsDeleted+w.GuideChannelsWritten+w.GuideChannelsDeleted > 0
}

// programmePlan is an incoming guide in the order it is written. An airing is
// encoded when it is compared and again when it is written: every one of a large
// guide encoded at once takes half as much memory again as the guide itself.
type programmePlan struct {
	in    map[programmeKey]*programmeIn
	order []programmeKey
}

type programmeIn struct {
	programme *Programme
	end       int64
	key       string // catch-up title key
	seen      bool
}

// planProgrammes keeps ps, whose airings the plan points to.
func planProgrammes(ps []Programme) programmePlan {
	ps = dedupeProgrammes(ps)
	p := programmePlan{in: make(map[programmeKey]*programmeIn, len(ps)), order: make([]programmeKey, 0, len(ps))}
	for i := range ps {
		k := guideProgrammeKey(ps[i])
		p.order = append(p.order, k)
		p.in[k] = &programmeIn{programme: &ps[i], end: ps[i].End.UnixMilli(), key: programmeTitleKey(ps[i].Item.Title)}
	}
	return p
}

// encoded is the airing in the form the stored guide is read in.
func (f guideForm) encoded(p *programmeIn) ([]byte, error) {
	if f.lean {
		return encodeAiring(*p.programme)
	}
	return json.Marshal(*p.programme)
}

// guideImportWriter writes one batch of so many rows, 0 for a write that says
// nothing about their cost, in a short transaction or in the one a caller holds.
type guideImportWriter func(rows int, write func(*sql.Tx) error) error

func inGuideImportTx(tx *sql.Tx) guideImportWriter {
	return func(_ int, write func(*sql.Tx) error) error { return write(tx) }
}

// writeGuideRows writes rows in batches of as many as size allows at the time.
func writeGuideRows[T any](write guideImportWriter, size func() int, rows []T, batch func(*sql.Tx, []T) error, saved func(int)) error {
	for len(rows) > 0 {
		n := min(size(), len(rows))
		if err := write(n, func(tx *sql.Tx) error { return batch(tx, rows[:n]) }); err != nil {
			return err
		}
		rows = rows[n:]
		if saved != nil {
			saved(n)
		}
	}
	return nil
}

// guideWriter returns how an import writes the guide of a source: the writer
// of one batch, the size of the next batch, and how many programmes to read at
// a time for the comparison.
func (s *Service) guideWriter(ctx context.Context, sourceID string) (guideImportWriter, func() int, int) {
	if store.DialectOf(s.o.DB) == store.Postgres {
		return s.postgresGuideWriter(ctx, sourceID), fixedGuideBatch(150), 500
	}
	var refreshed bool
	err := s.o.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_source_refresh WHERE id=?)`, sourceID).Scan(&refreshed)
	write, size := s.sqliteGuideWriter(ctx, sourceID, guideLogRule{wait: guideImportLogWait, first: err == nil && !refreshed, most: guideImportLogMost})
	return write, size, 5000
}

// unsignalledGuide marks, in livetv_source_refresh, a source whose guide has
// changed without anyone having been told. A refresh sets the mark with its
// first rows and takes it away with the signal at its end, so a refresh that is
// killed in between, whose rows the next one finds unchanged, is signalled by
// that one.
func unsignalledGuide(sourceID string) string { return unsignalledGuides + sourceID }

const unsignalledGuides = "unsignalled-guide:"

func markGuideWrites(ctx context.Context, writeBatch guideImportWriter, sourceID string) guideImportWriter {
	marked := false
	return func(rows int, write func(*sql.Tx) error) error {
		err := writeBatch(rows, func(tx *sql.Tx) error {
			if !marked {
				if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_source_refresh(id,updated_ms) VALUES(?,0) ON CONFLICT(id) DO NOTHING`, unsignalledGuide(sourceID)); err != nil {
					return err
				}
			}
			return write(tx)
		})
		marked = marked || err == nil
		return err
	}
}

// signalGuide tells every node that a guide changed, if it is marked: what is
// on, and for viewers with limits what they may watch, can be another now.
func signalGuide(ctx context.Context, tx *sql.Tx, d store.Dialect, sourceID string) (bool, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM livetv_source_refresh WHERE id=?`, unsignalledGuide(sourceID))
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if err := viewerpolicy.Advance(ctx, tx, d); err != nil {
		return false, err
	}
	return true, bumpImportedGuideEpoch(ctx, tx)
}

// signalUnfinishedGuides gives the signal of refreshes that were killed. The
// marks stay for the next refresh: one can be running on another node.
func (s *Service) signalUnfinishedGuides(ctx context.Context) error {
	var marked bool
	if err := s.o.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_source_refresh WHERE id LIKE '`+unsignalledGuides+`%')`).Scan(&marked); err != nil || !marked {
		return err
	}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := viewerpolicy.Advance(ctx, tx, store.DialectOf(s.o.DB)); err != nil {
		return err
	}
	if err := bumpImportedGuideEpoch(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func fixedGuideBatch(n int) func() int { return func() int { return n } }

func (s *Service) postgresGuideWriter(ctx context.Context, sourceID string) guideImportWriter {
	return func(_ int, write func(*sql.Tx) error) error {
		for {
			if err := yieldGuideImport(ctx); err != nil {
				return err
			}
			retry, err := s.postgresGuideBatch(ctx, sourceID, write)
			if !retry {
				return err
			}
		}
	}
}

func yieldGuideImport(ctx context.Context) error {
	timer := time.NewTimer(5 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *Service) postgresGuideBatch(ctx context.Context, sourceID string, write func(*sql.Tx) error) (retry bool, err error) {
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if locked, err := tryImportChannelWriter(ctx, tx); err != nil || !locked {
		return err == nil, err
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '250ms'`); err != nil {
		return false, err
	}
	// Source deletion shares the channel writer lock. Stop cleanly if the
	// source was removed between commits. The refresh lease excludes another
	// import of the same source while these batches are in progress.
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_sources WHERE id=?)`, sourceID).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		return false, core.ErrNotFound
	}
	if err := write(tx); err != nil {
		var state interface{ SQLState() string }
		if errors.As(err, &state) && (state.SQLState() == "55P03" || state.SQLState() == "40P01") {
			return true, nil
		}
		return false, err
	}
	return false, tx.Commit()
}

// guideExcerpt is how much guide a channel has at least that nobody can watch:
// what the console shows and guide matching reads of it. It lasts half a day
// beyond the next refresh, so that a guide never looks as if it had run out.
const guideExcerpt = 36 * time.Hour

func excerptEnd(src Source, now time.Time) time.Time {
	interval, _ := refreshInterval(src)
	return now.Add(max(guideExcerpt, interval+12*time.Hour))
}

// wholeGuides are the guide channels of a source that a channel in use follows.
// The others get an excerpt. It is nil, for all, when the source is not
// refreshed by itself: a channel that is switched on would never get the rest.
func wholeGuides(src Source, lineups ...[]Channel) map[string]bool {
	if _, refreshes := refreshInterval(src); !refreshes {
		return nil
	}
	whole := map[string]bool{}
	for i, channels := range lineups {
		for _, c := range channels {
			// The first lineup is this import's, which replaces the source's own.
			if c.Kind == "iptv" && c.Enabled && c.GuideID != "" && guideSource(c) == src.ID && (i == 0 || c.SourceID != src.ID) {
				whole[c.GuideID] = true
			}
		}
	}
	return whole
}

// excerpt is the plan without what is not stored of channels nobody can watch,
// and the channels of which that leaves something out.
func (p programmePlan) excerpt(whole map[string]bool, now, end time.Time) (programmePlan, map[string]bool) {
	cut := map[string]bool{}
	if whole == nil {
		return p, cut
	}
	from, until := now.Add(-guideLookback).UnixMilli(), end.UnixMilli()
	out := programmePlan{in: make(map[programmeKey]*programmeIn, len(p.in)), order: make([]programmeKey, 0, len(p.order))}
	for _, k := range p.order {
		if in := p.in[k]; whole[k.channel] || in.end > from && k.start < until {
			out.in[k], out.order = in, append(out.order, k)
		} else {
			cut[k.channel] = true
		}
	}
	return out, cut
}

// writeWholeGuides records which of the source's guide channels have their
// whole guide stored, also those the guide has nothing for. A channel that is
// switched on and has no such row makes the source due (planRefreshWith). With
// stored the import read the stored guide again, which can be an excerpt.
func writeWholeGuides(ctx context.Context, read queryer, write guideImportWriter, size func() int, source string, whole, cut map[string]bool, stored bool) error {
	rows, err := read.QueryContext(ctx, `SELECT k.id,k.guide_id,k.whole,CASE WHEN EXISTS(SELECT 1 FROM livetv_airings a WHERE a.channel=k.id) THEN 1 ELSE 0 END
		FROM livetv_airing_channels k WHERE k.source_id=?`, source)
	if err != nil {
		return err
	}
	type change struct {
		id    int64
		guide string
		query string
	}
	var changes []change
	seen := map[string]bool{}
	for rows.Next() {
		var c change
		var is, airs int
		if err := rows.Scan(&c.id, &c.guide, &is, &airs); err != nil {
			rows.Close()
			return err
		}
		seen[c.guide] = true
		switch {
		case airs == 0 && !whole[c.guide]:
			c.query = `DELETE FROM livetv_airing_channels WHERE id=?`
		case !cut[c.guide] && is == 0 && !stored:
			c.query = `UPDATE livetv_airing_channels SET whole=1 WHERE id=?`
		case cut[c.guide] && is != 0:
			c.query = `UPDATE livetv_airing_channels SET whole=0 WHERE id=?`
		default:
			continue
		}
		changes = append(changes, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for guide := range whole {
		if !seen[guide] && !stored {
			changes = append(changes, change{guide: guide})
		}
	}
	return writeGuideRows(write, size, changes, func(tx *sql.Tx, changes []change) error {
		if _, lean, err := guideForms(ctx, tx); err != nil || !lean {
			return err
		}
		for _, c := range changes {
			var err error
			if c.query != "" {
				_, err = tx.ExecContext(ctx, c.query, c.id)
			} else {
				_, err = tx.ExecContext(ctx, `INSERT INTO livetv_airing_channels(source_id,guide_id,longest_ms) VALUES(?,?,0) ON CONFLICT(source_id,guide_id) DO NOTHING`, source, c.guide)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}, nil)
}

// guideImport is one import of a source's guide.
type guideImport struct {
	source string
	// storage is the source's partition in livetv_programmes.
	storage string
	// form is the form the stored guide is read in. What is
	// written goes into every form there is at the time (guideForms).
	form         guideForm
	plan         programmePlan
	now          time.Time
	archiveSince map[string]int64
	first        map[string]bool // the guide channels to write before the others
	saved        func(int)
}

// apply compares exact stored bytes and retains omitted, ended programmes
// inside their archive windows. An import reads by pages, releasing its
// connection between them and before all writes.
func (g guideImport) apply(ctx context.Context, read queryer, writeBatch guideImportWriter, batch func() int, pageSize int) (importWrites, error) {
	var w importWrites
	in := g.plan.in
	nowMS := g.now.UnixMilli()
	var gone []programmeKey
	longest := map[string]int64{}
	stored := func(k programmeKey, end int64) {
		longest[k.channel] = max(longest[k.channel], end-k.start)
		w.figures.programmes++
		if w.figures.from == 0 || k.start < w.figures.from {
			w.figures.from = k.start
		}
		w.figures.until = max(w.figures.until, end)
		w.guideChannels = len(longest)
	}
	for k, p := range in {
		stored(k, p.end)
	}
	query, args := `SELECT channel_id, start_ms, end_ms, data, title_key FROM livetv_programmes
		WHERE source_id=? AND (channel_id,start_ms) > (?,?) ORDER BY channel_id,start_ms LIMIT ?`, []any{g.storage}
	if g.form.lean {
		query, args = `SELECT k.guide_id, p.start_ms, p.end_ms, p.data, p.title_key FROM livetv_airing_channels k CROSS JOIN livetv_airings p
			WHERE k.source_id=?1 AND p.channel=k.id AND k.guide_id>=?2 AND (k.guide_id>?2 OR p.start_ms>?3) ORDER BY k.guide_id,p.start_ms LIMIT ?4`, []any{g.source}
	}
	after := programmeKey{start: math.MinInt64}
	for {
		rows, err := read.QueryContext(ctx, query, append(args[:1:1], after.channel, after.start, pageSize)...)
		if err != nil {
			return w, err
		}
		count := 0
		for rows.Next() {
			var k programmeKey
			var end int64
			var data, key []byte
			if err := rows.Scan(&k.channel, &k.start, &end, &data, &key); err != nil {
				rows.Close()
				return w, err
			}
			after = k
			count++
			cur, ok := in[k]
			switch {
			case !ok:
				if since, archived := g.archiveSince[k.channel]; archived && end <= nowMS && end >= since {
					w.ProgrammesKept++
					stored(k, end)
					continue
				}
				gone = append(gone, k)
			case cur.end == end && bytes.Equal(g.form.storedTitleKey(cur.key), key):
				encoded, err := g.form.encoded(cur)
				if err != nil {
					rows.Close()
					return w, err
				}
				if cur.seen = bytes.Equal(encoded, data); cur.seen {
					w.ProgrammesKept++
				}
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return w, err
		}
		if count < pageSize {
			break
		}
		if err := yieldGuideImport(ctx); err != nil {
			return w, err
		}
	}
	changes := planGuideChanges(g.plan, gone, g.first)
	for {
		write, remove, finished := changes.turn(batch())
		if len(write)+len(remove) == 0 {
			return w, nil
		}
		airings := make([]airingRow, 0, len(write))
		for _, k := range write {
			p := in[k]
			data, err := encodeAiring(*p.programme)
			if err != nil {
				return w, err
			}
			airings = append(airings, airingRow{k, p.end, data, airingTitleKey(p.key)})
		}
		final := make(map[string]int64, len(finished))
		for _, channel := range finished {
			final[channel] = longest[channel]
		}
		if err := writeBatch(len(write)+len(remove), func(tx *sql.Tx) error {
			old, lean, err := guideForms(ctx, tx)
			if err != nil {
				return err
			}
			if lean {
				if err := writeAirings(ctx, tx, g.source, airings, remove, final, false); err != nil {
					return err
				}
			}
			if old {
				return g.writeOld(ctx, tx, write, remove)
			}
			return nil
		}); err != nil {
			return w, err
		}
		w.ProgrammesWritten += len(write)
		w.ProgrammesDeleted += len(remove)
		if g.saved != nil && len(write) > 0 {
			g.saved(w.ProgrammesKept + w.ProgrammesWritten)
		}
	}
}

// writeOld writes livetv_programmes, for as long as it is read.
func (g guideImport) writeOld(ctx context.Context, tx *sql.Tx, write, remove []programmeKey) error {
	if len(remove) > 0 {
		args := []any{g.storage}
		for _, k := range remove {
			args = append(args, k.channel, k.start)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM livetv_programmes WHERE source_id=? AND (channel_id,start_ms) IN (`+batchValues("(?,?)", len(remove))+`)`, args...); err != nil {
			return err
		}
	}
	if len(write) == 0 {
		return nil
	}
	args := make([]any, 0, len(write)*6)
	for _, k := range write {
		p := g.plan.in[k]
		data, err := json.Marshal(*p.programme)
		if err != nil {
			return err
		}
		args = append(args, g.storage, k.channel, k.start, p.end, data, p.key)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data,title_key) VALUES `+batchValues("(?,?,?,?,?,?)", len(write))+`
		ON CONFLICT(source_id,channel_id,start_ms) DO UPDATE SET end_ms=excluded.end_ms, data=excluded.data, title_key=excluded.title_key`, args...)
	return err
}

// guideChanges is what an import writes and removes, a channel at a time and
// in the order of the airings. A provider that moves its times replaces most
// of a channel's airings, and what is on now decides what a viewer may watch,
// so an old airing goes in the same turn as the new ones it overlaps.
type guideChanges struct {
	in       map[programmeKey]*programmeIn
	channels []*guideChannelChange
}

type guideChannelChange struct {
	channel       string
	write, remove []programmeKey
}

func planGuideChanges(plan programmePlan, gone []programmeKey, first map[string]bool) *guideChanges {
	changes := &guideChanges{in: plan.in}
	byID := map[string]*guideChannelChange{}
	of := func(channel string) *guideChannelChange {
		c := byID[channel]
		if c == nil {
			c = &guideChannelChange{channel: channel}
			byID[channel] = c
			changes.channels = append(changes.channels, c)
		}
		return c
	}
	for _, k := range plan.order {
		if !plan.in[k].seen {
			c := of(k.channel)
			c.write = append(c.write, k)
		}
	}
	for _, k := range gone {
		c := of(k.channel)
		c.remove = append(c.remove, k)
	}
	byStart := func(a, b programmeKey) int { return cmp.Compare(a.start, b.start) }
	for _, c := range changes.channels {
		slices.SortFunc(c.write, byStart)
		slices.SortFunc(c.remove, byStart)
	}
	slices.SortStableFunc(changes.channels, func(a, b *guideChannelChange) int {
		switch {
		case first[a.channel] == first[b.channel]:
			return 0
		case first[a.channel]:
			return -1
		}
		return 1
	})
	return changes
}

// turn takes about size rows for the next turn, none when all are taken, and
// names the channels that have none left.
func (g *guideChanges) turn(size int) (write, remove []programmeKey, finished []string) {
	for len(g.channels) > 0 && len(write)+len(remove) < size {
		c := g.channels[0]
		n := min(size-len(write)-len(remove), len(c.write))
		until := int64(math.MinInt64)
		for _, k := range c.write[:n] {
			until = max(until, g.in[k].end)
		}
		write, c.write = append(write, c.write[:n]...), c.write[n:]
		n = 0
		for n < len(c.remove) && (c.remove[n].start < until || len(c.write) == 0 && len(write)+len(remove)+n < size) {
			n++
		}
		remove, c.remove = append(remove, c.remove[:n]...), c.remove[n:]
		if len(c.write)+len(c.remove) > 0 {
			break
		}
		finished = append(finished, c.channel)
		g.channels = g.channels[1:]
	}
	return write, remove, finished
}

// writeSourceChannels makes the source's stored channel rows equal cs (each
// already encoded): unchanged rows stay untouched.
// stored, when not nil, is the source's stored rows as tx holds them
// (importSnapshot.sourceRows); otherwise they are read here.
func writeSourceChannels(ctx context.Context, tx *sql.Tx, d store.Dialect, batch int, sourceID string, ids []string, data [][]byte, stored map[string][]byte, saved func(int)) (importWrites, error) {
	var w importWrites
	if stored == nil {
		rows, err := tx.QueryContext(ctx, `SELECT id, data FROM livetv_channels WHERE `+store.JSONText(d, "data", "sourceId")+`=?`, sourceID)
		if err != nil {
			return w, err
		}
		stored = map[string][]byte{}
		for rows.Next() {
			var id string
			var b []byte
			if err := rows.Scan(&id, &b); err != nil {
				rows.Close()
				return w, err
			}
			stored[id] = b
		}
		if err := rows.Close(); err != nil {
			return w, err
		}
		if err := rows.Err(); err != nil {
			return w, err
		}
	}
	keep := make(map[string]bool, len(ids))
	var write []int
	for i, id := range ids {
		keep[id] = true
		if old, ok := stored[id]; !ok || !bytes.Equal(old, data[i]) {
			write = append(write, i)
		}
	}
	var gone []string
	for id := range stored {
		if !keep[id] {
			gone = append(gone, id)
		}
	}
	for start := 0; start < len(gone); start += batch {
		end := min(start+batch, len(gone))
		marks := strings.TrimSuffix(strings.Repeat("?,", end-start), ",")
		args := make([]any, 0, end-start)
		for _, id := range gone[start:end] {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM livetv_channels WHERE id IN (`+marks+`)`, args...); err != nil {
			return w, err
		}
		w.ChannelsDeleted += end - start
	}
	for start := 0; start < len(write); start += batch {
		end := min(start+batch, len(write))
		marks := make([]string, 0, end-start)
		args := make([]any, 0, (end-start)*2)
		for _, i := range write[start:end] {
			marks = append(marks, "(?,?)")
			args = append(args, ids[i], data[i])
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_channels(id,data) VALUES `+strings.Join(marks, ",")+` ON CONFLICT(id) DO UPDATE SET data=excluded.data`, args...); err != nil {
			return w, err
		}
		w.ChannelsWritten += end - start
	}
	if saved != nil {
		saved(len(ids))
	}
	return w, nil
}

type guideChannelRow struct{ name, logo, names string }

// writeGuideChannels makes the source's guide channel rows match g: named
// guide channels, plus programme-only channel IDs (named after themselves).
// Unchanged rows stay untouched.
func writeGuideChannels(ctx context.Context, read queryer, writeBatch guideImportWriter, batch func() int, sourceID string, g XMLGuide) (importWrites, error) {
	var w importWrites
	want, err := planGuideChannels(g)
	if err != nil {
		return w, err
	}
	rows, err := read.QueryContext(ctx, `SELECT guide_id, name, logo, names FROM livetv_guide_channels WHERE source_id=?`, sourceID)
	if err != nil {
		return w, err
	}
	var gone []string
	same := map[string]bool{}
	for rows.Next() {
		var id string
		var r guideChannelRow
		if err := rows.Scan(&id, &r.name, &r.logo, &r.names); err != nil {
			rows.Close()
			return w, err
		}
		if cur, ok := want[id]; !ok {
			gone = append(gone, id)
		} else if cur == r {
			same[id] = true
		}
	}
	if err := rows.Close(); err != nil {
		return w, err
	}
	if err := rows.Err(); err != nil {
		return w, err
	}
	var changed []string
	for id := range want {
		if !same[id] {
			changed = append(changed, id)
		}
	}
	if err := writeGuideRows(writeBatch, batch, changed, func(tx *sql.Tx, ids []string) error {
		args := make([]any, 0, len(ids)*5)
		for _, id := range ids {
			r := want[id]
			args = append(args, sourceID, id, r.name, r.logo, r.names)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO livetv_guide_channels(source_id,guide_id,name,logo,names) VALUES `+batchValues("(?,?,?,?,?)", len(ids))+`
			ON CONFLICT(source_id,guide_id) DO UPDATE SET name=excluded.name, logo=excluded.logo, names=excluded.names`, args...)
		return err
	}, func(n int) { w.GuideChannelsWritten += n }); err != nil {
		return w, err
	}
	if err := writeGuideRows(writeBatch, batch, gone, func(tx *sql.Tx, ids []string) error {
		args := []any{sourceID}
		for _, id := range ids {
			args = append(args, id)
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM livetv_guide_channels WHERE source_id=? AND guide_id IN (`+batchValues("?", len(ids))+`)`, args...)
		return err
	}, func(n int) { w.GuideChannelsDeleted += n }); err != nil {
		return w, err
	}

	return w, nil
}

func planGuideChannels(g XMLGuide) (map[string]guideChannelRow, error) {
	want := map[string]guideChannelRow{}
	for id, c := range g.Channels {
		if id == "" {
			continue
		}
		names := g.Names[id]
		if names == nil {
			names = []string{}
		}
		b, err := json.Marshal(names)
		if err != nil {
			return nil, err
		}
		name := strings.TrimSpace(c.Name)
		if name == "" {
			name = id
		}
		want[id] = guideChannelRow{name, c.Logo, string(b)}
	}
	for _, p := range g.Programmes {
		if _, ok := want[p.ChannelID]; !ok && p.ChannelID != "" {
			want[p.ChannelID] = guideChannelRow{p.ChannelID, "", "[]"}
		}
	}
	return want, nil
}

func init() {
	// A refresh's time is the schedule anchor, not policy: it lives outside
	// livetv_sources (whose writes advance the viewer-policy epoch), so an
	// unchanged refresh records it without rewriting the source.
	store.Register("livetv", 14, `CREATE TABLE livetv_source_refresh(id TEXT PRIMARY KEY, updated_ms BIGINT NOT NULL);`)
}

// writeImportedSource stores an imported source. The row (and its row lock)
// is written only when the source itself changed or a refresh error is to be
// cleared, and it reports whether it was; every import records its time in
// livetv_source_refresh. Callers hold lockSourceEdits for the source.
func (s *Service) writeImportedSource(ctx context.Context, tx *sql.Tx, src *Source) (bool, error) {
	written, err := s.writeImportedSourceConfig(ctx, tx, src)
	if err != nil {
		return false, err
	}
	return written, stampImportedSource(ctx, tx, *src)
}

func (s *Service) writeImportedSourceConfig(ctx context.Context, tx *sql.Tx, src *Source) (bool, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE id=?`, src.ID).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	write := err != nil
	src.PlaybackCDNDomains = nil
	renamed := false
	src.AutoAddGuideTabs = false
	if !write {
		old, _, derr := s.decodeSource(raw)
		if derr == nil {
			if err := refreshGuideTabs(ctx, tx, old, src); err != nil {
				return false, err
			}
		}
		// The owner can edit playback grants while a provider import is in flight.
		if derr == nil && sourcePluginID(*src) == sourcePluginID(old) {
			src.PlaybackCDNDomains = old.PlaybackCDNDomains
		}
		if derr == nil && src.Priority == 0 && old.Priority > 0 {
			src.Priority = old.Priority
		}
		renamed = derr == nil && old.Name != src.Name
		write = derr != nil || old.LastError != "" || old.LastErrorAt != nil || old.RefreshFailures != 0 || !sameStoredSource(old, *src)
	}
	if write {
		b, err := s.encodeSource(*src)
		if err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO livetv_sources(id,data) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, src.ID, b); err != nil {
			return false, err
		}
		if renamed {
			if _, err = tx.ExecContext(ctx, `UPDATE livetv_channel_epoch SET generation=generation+1 WHERE id=1`); err != nil {
				return false, err
			}
		}
	}
	return write, nil
}

func stampImportedSource(ctx context.Context, tx *sql.Tx, src Source) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO livetv_source_refresh(id,updated_ms) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET updated_ms=excluded.updated_ms`, src.ID, src.UpdatedAt.UnixMilli())
	return err
}

// sameStoredSource compares what a source row holds apart from its refresh
// time. Secrets are compared opened: sealing them is randomised.
func sameStoredSource(a, b Source) bool {
	a, b = storedSource(a), storedSource(b)
	a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
	ja, err1 := json.Marshal(a)
	jb, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(ja, jb)
}

// overlayRefreshStamps gives each source the time of its latest refresh,
// which an unchanged import records only in livetv_source_refresh.
func (s *Service) overlayRefreshStamps(ctx context.Context, srcs []Source) error {
	if len(srcs) == 0 {
		return nil
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT id, updated_ms FROM livetv_source_refresh`)
	if err != nil {
		return err
	}
	defer rows.Close()
	at := map[string]int64{}
	for rows.Next() {
		var id string
		var ms int64
		if err := rows.Scan(&id, &ms); err != nil {
			return err
		}
		at[id] = ms
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range srcs {
		if ms, ok := at[srcs[i].ID]; ok && ms > srcs[i].UpdatedAt.UnixMilli() {
			srcs[i].UpdatedAt = time.UnixMilli(ms).UTC()
		}
	}
	return nil
}

// finishImportedGuide plans against the newly committed guide without
// holding a writer. If another lineup edit wins the race, plan again from
// that revision instead of writing stale channel or owner settings.
func (s *Service) finishImportedGuide(ctx context.Context, write guideImportWriter, src Source, stored []Channel, batch int) (bool, []string, error) {
	for {
		var generation int64
		if err := s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&generation); err != nil {
			return false, nil, err
		}
		rows, err := s.o.DB.QueryContext(ctx, `SELECT id,data FROM livetv_channels WHERE `+store.JSONText(store.DialectOf(s.o.DB), "data", "kind")+`='iptv' ORDER BY id`)
		if err != nil {
			return false, nil, err
		}
		all, err := decodeChannelRows(rows)
		if err != nil {
			return false, nil, err
		}
		sortChannels(all)
		updates, invalidated, err := s.planAutoBackups(ctx, s.o.DB, all)
		if err != nil {
			return false, nil, err
		}
		var current int64
		var signalled bool
		err = write(0, func(tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&current); err != nil || current != generation {
				return err
			}
			if err := writeAutoBackupUpdates(ctx, tx, batch, updates); err != nil {
				return err
			}
			var err error
			if signalled, err = signalGuide(ctx, tx, store.DialectOf(s.o.DB), src.ID); err != nil {
				return err
			}
			if len(updates) > 0 && !signalled {
				if err := bumpImportedGuideEpoch(ctx, tx); err != nil {
					return err
				}
			}
			return stampImportedSource(ctx, tx, src)
		})
		if err != nil {
			return false, nil, err
		}
		if current == generation {
			applyAutoBackupUpdates(stored, updates)
			return signalled || len(updates) > 0, invalidated, nil
		}
	}
}

func (s *Service) publishPartialGuideImport(ctx context.Context, sourceID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	write := s.postgresGuideWriter(ctx, sourceID)
	if store.DialectOf(s.o.DB) == store.SQLite {
		// Not waiting for the write-ahead log, which an import can have filled.
		write, _ = s.sqliteGuideWriter(ctx, sourceID, guideLogRule{})
	}
	err := write(0, func(tx *sql.Tx) error {
		_, err := signalGuide(ctx, tx, store.DialectOf(s.o.DB), sourceID)
		return err
	})
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		s.logger().Warn("Could not refresh the Live TV guide after an interrupted import", "source", sourceID, "error", err)
	}
}

func bumpImportedGuideEpoch(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE livetv_channel_epoch SET generation=generation+1 WHERE id=1`)
	return err
}

// beginImportLineup checks the snapshot under the channel writer lock. On
// PostgreSQL a busy writer or a stale snapshot is retried after releasing
// the connection, so decoding a fresh lineup never holds the writer.
func (s *Service) beginImportLineup(ctx context.Context, d store.Dialect, sourceID string, snapshot *importSnapshot) (*sql.Tx, *importSnapshot, error) {
	for {
		tx, err := s.o.DB.BeginTx(ctx, nil)
		if err != nil {
			return nil, nil, err
		}
		if d != store.Postgres {
			return tx, snapshot, nil
		}
		locked, err := tryImportChannelWriter(ctx, tx)
		if err != nil {
			tx.Rollback()
			return nil, nil, err
		}
		if locked {
			var generation int64
			err := tx.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&generation)
			if err == nil && generation == snapshot.gen {
				return tx, snapshot, nil
			}
			tx.Rollback()
			if err != nil {
				return nil, nil, err
			}
			snapshot, err = readImportSnapshot(ctx, s.o.DB, sourceID)
			if err != nil {
				return nil, nil, err
			}
		} else {
			tx.Rollback()
		}
		if err := yieldGuideImport(ctx); err != nil {
			return nil, nil, err
		}
	}
}

func tryImportChannelWriter(ctx context.Context, tx *sql.Tx) (bool, error) {
	var locked bool
	err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(CAST(? AS BIGINT))`, store.LockHash(channelWriterLockKey)).Scan(&locked)
	return locked, err
}
