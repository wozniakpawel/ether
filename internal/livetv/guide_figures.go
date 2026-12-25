package livetv

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// The console shows how much guide each source has. Counting it reads the whole
// guide, which is minutes on a hard disk, and a page waited for it. So a refresh
// stores what it wrote, and what no refresh has stored yet is counted behind the
// page, in small reads, and isn't shown until then.

// sourceFigures say what the stored guide of a source holds.
type sourceFigures struct {
	channels, programmes int
	from, until          int64 // 0 without programmes
}

// Four rows beside a source's refresh time hold them.
const guideFigures = "figures:"

func figureID(part, source string) string { return guideFigures + part + ":" + source }

func (f sourceFigures) rows(source string) map[string]int64 {
	return map[string]int64{
		figureID("channels", source): int64(f.channels), figureID("programmes", source): int64(f.programmes),
		figureID("from", source): f.from, figureID("until", source): f.until,
	}
}

func writeSourceFigures(ctx context.Context, tx *sql.Tx, source string, f sourceFigures, replace bool) error {
	conflict := `NOTHING`
	if replace {
		conflict = `UPDATE SET updated_ms=excluded.updated_ms`
	}
	rows := f.rows(source)
	for _, id := range slices.Sorted(maps.Keys(rows)) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_source_refresh(id,updated_ms) VALUES(?,?) ON CONFLICT(id) DO `+conflict, id, rows[id]); err != nil {
			return err
		}
	}
	return nil
}

func deleteSourceFigures(ctx context.Context, tx *sql.Tx, source string) error {
	for id := range (sourceFigures{}).rows(source) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM livetv_source_refresh WHERE id=?`, id); err != nil {
			return err
		}
	}
	return nil
}

// storedFigures are the figures of every source that has some.
func (s *Service) storedFigures(ctx context.Context) (map[string]sourceFigures, error) {
	rows, err := s.o.DB.QueryContext(ctx, `SELECT id,updated_ms FROM livetv_source_refresh WHERE id LIKE '`+guideFigures+`%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]sourceFigures{}
	for rows.Next() {
		var id string
		var value int64
		if err := rows.Scan(&id, &value); err != nil {
			return nil, err
		}
		part, source, _ := strings.Cut(strings.TrimPrefix(id, guideFigures), ":")
		f := out[source]
		switch part {
		case "channels":
			f.channels = int(value)
		case "programmes":
			f.programmes = int(value)
		case "from":
			f.from = value
		case "until":
			f.until = value
		}
		out[source] = f
	}
	return out, rows.Err()
}

// figureChannels is how many guide channels one read counts.
const figureChannels = 100

func (s *Service) countGuideChannels(ctx context.Context, source string) (n int, err error) {
	err = s.o.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM livetv_active_guide_channels WHERE source_id=?`, source).Scan(&n)
	return n, err
}

// countFigures counts the guide of a source, in reads that an index answers.
func (s *Service) countFigures(ctx context.Context, source string) (sourceFigures, error) {
	var f sourceFigures
	var err error
	if f.channels, err = s.countGuideChannels(ctx, source); err != nil {
		return f, err
	}
	listed := 0
	for after := ""; ; {
		rows, err := s.o.DB.QueryContext(ctx, `SELECT k.guide_id,(SELECT COUNT(*) FROM livetv_airings p WHERE p.channel=k.id),
			(SELECT MIN(p.start_ms) FROM livetv_airings p WHERE p.channel=k.id),
			(SELECT p.end_ms FROM livetv_airings p WHERE p.channel=k.id ORDER BY p.start_ms DESC LIMIT 1)
			FROM livetv_airing_channels k WHERE k.source_id=? AND k.guide_id>? ORDER BY k.guide_id LIMIT ?`, source, after, figureChannels)
		if err != nil {
			return f, err
		}
		read := 0
		for rows.Next() {
			var programmes int
			var from, until sql.NullInt64
			if err := rows.Scan(&after, &programmes, &from, &until); err != nil {
				rows.Close()
				return f, err
			}
			read++
			if programmes == 0 {
				continue
			}
			listed++
			f.programmes += programmes
			if f.from == 0 || from.Int64 < f.from {
				f.from = from.Int64
			}
			f.until = max(f.until, until.Int64)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return f, err
		}
		if read < figureChannels {
			break
		}
		select {
		case <-ctx.Done():
			return f, ctx.Err()
		case <-time.After(20 * time.Millisecond): // whoever waits for the disk goes first
		}
	}
	if f.channels == 0 {
		f.channels = listed
	}
	return f, nil
}

// countBehind counts the sources without figures, while nobody waits. An update
// that copies the guide has the disk for itself first, and the refresh of a source
// stores its figures anyway.
func (s *Service) countBehind(sources []string) {
	if len(sources) == 0 {
		return
	}
	s.behind(&s.figuresBusy, func(ctx context.Context) error {
		if form, err := s.guideForm(ctx); err != nil || !form.lean {
			return err
		}
		for _, source := range sources {
			f, err := s.countFigures(ctx, source)
			if err != nil {
				return err
			}
			if err := s.guideWrite(ctx, source, func(tx *sql.Tx) error { return writeSourceFigures(ctx, tx, source, f, false) }); err != nil {
				return err
			}
		}
		s.notifySourcesChanged()
		return nil
	})
}

func (s *Service) guideWrite(ctx context.Context, source string, write func(*sql.Tx) error) error {
	writer, _, _ := s.guideWriter(ctx, source)
	return writer(0, write)
}

// behind runs one piece of work at a time that no request waits for.
func (s *Service) behind(busy *sync.Mutex, work func(context.Context) error) {
	ctx := s.serviceContext()
	if ctx == nil || ctx.Err() != nil || !busy.TryLock() {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer busy.Unlock()
		if err := work(ctx); err != nil && ctx.Err() == nil {
			s.logger().Debug("Live TV guide figures not read", "error", err)
		}
	}()
}

// guideEnds is when the guide of each channel ends that an enabled channel
// follows, 0 for one without programmes. Reading that seeks once for each of
// them, so requests take what the planner of the refreshes or an earlier look
// found, and have it read anew behind them.
type guideEnds struct {
	at    time.Time
	epoch int64
	ends  map[guideKey]int64
}

const (
	guideEndsFresh = 5 * time.Minute
	guideEndsBatch = 500
)

// knownGuideEnds never waits. nil is that nobody has looked yet.
func (s *Service) knownGuideEnds(ctx context.Context) (map[guideKey]int64, error) {
	var epoch int64
	if err := s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&epoch); err != nil {
		return nil, err
	}
	last := s.guideEnds.Load()
	if last == nil || last.epoch != epoch || s.o.Now().Sub(last.at) >= guideEndsFresh {
		s.behind(&s.guideEndsBusy, func(ctx context.Context) error {
			before := s.guideEnds.Load()
			ends, err := s.readGuideEnds(ctx, nil)
			if err == nil && (before == nil || !maps.Equal(before.ends, ends)) {
				s.notifySourcesChanged()
			}
			return err
		})
	}
	if last == nil {
		return nil, nil
	}
	return last.ends, nil
}

// readGuideEnds looks when the guides of these channels end, or of all that an
// enabled channel follows.
func (s *Service) readGuideEnds(ctx context.Context, used map[guideKey]bool) (map[guideKey]int64, error) {
	next := guideEnds{at: s.o.Now(), ends: map[guideKey]int64{}}
	if err := s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&next.epoch); err != nil {
		return nil, err
	}
	if used == nil {
		var err error
		if used, err = s.refreshGuideKeys(ctx); err != nil {
			return nil, err
		}
	}
	for keys := range slices.Chunk(slices.Collect(maps.Keys(used)), guideEndsBatch) {
		part := map[guideKey]bool{}
		for _, k := range keys {
			part[k], next.ends[k] = true, 0
		}
		ends, err := s.lastProgrammeEnds(ctx, part)
		if err != nil {
			return nil, err
		}
		maps.Copy(next.ends, ends)
	}
	s.guideEnds.Store(&next)
	return next.ends, nil
}
