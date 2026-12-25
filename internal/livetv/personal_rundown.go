package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("livetv", 7, `CREATE TABLE livetv_personal(viewer_id INTEGER NOT NULL,channel_id TEXT NOT NULL,day TEXT NOT NULL,rundown TEXT NOT NULL,cursor_ms BIGINT NOT NULL,built_at BIGINT NOT NULL,away_ms BIGINT NOT NULL DEFAULT 0,PRIMARY KEY(viewer_id,channel_id,day));`)
	store.RegisterViewerTable("livetv", "livetv_personal", "viewer_id", store.ViewerMergeMove, "channel_id", "day")
	store.RegisterViewerTable("livetv", "livetv_search_virtual", "viewer_id", store.ViewerMergeDrop)
}

type personalKey struct {
	viewer  int64
	channel string
}
type personalClock struct {
	cursor                     int64
	at, timeAway, welcomeUntil time.Time
	active                     bool
	// saved is when advancePersonal last stored cursor_ms.
	saved time.Time
}

// personalClockSave spaces advancePersonal's writes of a running clock. A
// crash loses at most this much channel time; endPersonal saves the exact
// cursor when the viewer leaves.
const personalClockSave = 15 * time.Second

type personalRow struct {
	programmes []Programme
	cursor     int64
	built      time.Time
}

func (s *Service) wakePersonalLoop() {
	if s.personalWake != nil {
		select {
		case s.personalWake <- struct{}{}:
		default:
		}
	}
}

func (s *Service) readPersonal(ctx context.Context, k personalKey) (personalRow, error) {
	var r personalRow
	var b []byte
	var built int64
	err := s.o.DB.QueryRowContext(ctx, `SELECT rundown,cursor_ms,built_at FROM livetv_personal WHERE viewer_id=? AND channel_id=? ORDER BY built_at DESC LIMIT 1`, k.viewer, k.channel).Scan(&b, &r.cursor, &built)
	if err == nil {
		err = json.Unmarshal(b, &r.programmes)
		r.built = time.UnixMilli(built)
	}
	return r, err
}

// immutablePersonal keeps the frozen part of a rundown: programmes starting
// by now+30 min, back to since. Before since a programme is history no guide
// shows and no repeat rule reads; keeping it made every rebuild carry the
// channel's whole past.
func immutablePersonal(old []Programme, now, since time.Time) ([]Programme, time.Time) {
	var keep []Programme
	end := now
	for _, p := range old {
		if !p.Start.After(now.Add(30*time.Minute)) && p.End.After(since) {
			keep = append(keep, p)
			if p.End.After(end) {
				end = p.End
			}
		}
	}
	return keep, end
}

// composePersonal preserves all programmes whose start falls in the frozen
// window, including a programme that straddles its boundary.
func composePersonal(c Channel, old []Programme, picks []core.PersonalPick, now time.Time) []Programme {
	out, at := immutablePersonal(old, now, now.Add(-personalHistory(c)))
	until := now.Add(48 * time.Hour)
	last := map[core.RatingKey]time.Time{}
	showTime := map[string]int64{}
	kindTime := map[string]float64{}
	pickTime := map[core.RatingKey]float64{}
	for _, p := range out {
		last[p.Item.Key] = p.Start
		if p.Item.ShowKey != 0 {
			showTime[p.Start.Format("2006-01-02")+p.Item.ShowKey.String()] += p.End.Sub(p.Start).Milliseconds()
		}
	}
	weights := map[string]float64{}
	for _, i := range c.Personal.Ingredients {
		if i.Enabled && i.Share > 0 {
			if i.Kind == "collections" {
				for _, key := range i.Collections {
					weights["collection:"+key.String()] = i.Share / math.Max(1, float64(len(i.Collections)))
				}
			} else {
				weights[i.Kind] = i.Share
			}
		}
	}
	for at.Before(until) {
		best := -1
		merit := math.Inf(-1)
		lens := ""
		var block *Block
		local := at.In(zoneOf(c.Timezone))
		minute := local.Hour()*60 + local.Minute()
		for i := range c.Blocks {
			b := &c.Blocks[i]
			day := len(b.Days) == 0
			for _, d := range b.Days {
				day = day || d == int(local.Weekday())
			}
			if day && minute >= b.Start && minute < b.End {
				block = b
				lens = b.Name
				break
			}
		}
		for i, p := range picks {
			if p.Title == nil || p.Title.Runtime <= 0 {
				continue
			}
			t := p.Title
			duration := t.Runtime.Milliseconds()
			if prev, ok := last[t.Key]; ok && at.Sub(prev) < time.Duration(c.Personal.RepeatHours)*time.Hour {
				continue
			}
			if c.Personal.NightMaxMinutes > 0 && (local.Hour() >= 22 || local.Hour() < 6) && t.Runtime > time.Duration(c.Personal.NightMaxMinutes)*time.Minute {
				continue
			}
			dayShow := local.Format("2006-01-02") + t.ShowKey.String()
			if t.ShowKey != 0 && c.Personal.MaxShowShare > 0 && showTime[dayShow]+duration > int64(c.Personal.MaxShowShare)*864000 {
				continue
			}
			if block != nil && block.Filter != nil {
				f := block.Filter
				if len(f.Genres) > 0 {
					match := false
					for _, a := range f.Genres {
						for _, g := range t.Genres {
							match = match || a == g
						}
					}
					if !match {
						continue
					}
				}
			}
			weight := weights[p.Kind]
			if weight <= 0 {
				continue
			}
			score := -kindTime[p.Kind]/weight + math.Min(p.Score, 1) - pickTime[t.Key]
			if score > merit {
				best = i
				merit = score
			}
		}
		if best < 0 {
			end := at.Add(5 * time.Minute)
			out = append(out, Programme{ID: fmt.Sprintf("%s-%d", c.ID, at.UnixMilli()), ChannelID: c.ID, Start: at, End: end, Item: Item{Slate: offAirSlate, Title: c.Name, DurationMS: end.Sub(at).Milliseconds()}})
			at = end
			continue
		}
		pick := picks[best]
		it := personalItem(*pick.Title)
		end := at.Add(time.Duration(it.DurationMS) * time.Millisecond)
		out = append(out, Programme{ID: fmt.Sprintf("%s-%d", c.ID, at.UnixMilli()), ChannelID: c.ID, Start: at, End: end, Item: it, Reason: pick.Reason, Lens: lens})
		last[it.Key] = at
		pickTime[it.Key] += 1
		if it.ShowKey != 0 {
			showTime[local.Format("2006-01-02")+it.ShowKey.String()] += it.DurationMS
		}
		kindTime[pick.Kind] += float64(it.DurationMS)
		at = end
	}
	return out
}

// personalHistory is how far back of the channel clock a rundown keeps
// programmes: the guide's lookback, or the repeat window when that is
// longer, since composing reads past starts to avoid repeats. The index
// only needs the guide's lookback (personalIndexed).
func personalHistory(c Channel) time.Duration {
	h := guideLookback
	if c.Personal != nil {
		h = max(h, time.Duration(c.Personal.RepeatHours)*time.Hour)
	}
	return h
}

// personalIndexed drops programmes the guide can no longer ask for from the
// rows indexed for reads.
func personalIndexed(ps []Programme, cursor time.Time) []Programme {
	since := cursor.Add(-guideLookback)
	out := make([]Programme, 0, len(ps))
	for _, p := range ps {
		if p.End.After(since) {
			out = append(out, p)
		}
	}
	return out
}

func (s *Service) buildPersonal(ctx context.Context, c Channel, u *core.User) error {
	k := personalKey{u.ID, c.ID}
	old, err := s.readPersonal(ctx, k)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	now := s.o.Now()
	if !old.built.IsZero() && now.Sub(old.built) < 10*time.Minute {
		return nil
	}
	s.personalMu.Lock()
	revision := s.personalDirty[u.ID]
	prior := s.personalRecipes[k]
	s.personalMu.Unlock()
	var generation uint64
	if s.o.Watchlist != nil {
		generation = s.o.Watchlist.Generation()
	}
	pol, _ := s.Policy(ctx, u.ID)
	fingerprint, _ := json.Marshal(struct {
		Recipe              *PersonalRecipe
		Blocks              []Block
		Viewer              *core.User
		Policy              Policy
		Revision, Watchlist uint64
	}{c.Personal, c.Blocks, u, pol, revision, generation})
	if prior == string(fingerprint) && now.Sub(old.built) < time.Hour {
		return nil
	}
	cursor := old.cursor
	if cursor == 0 || !c.Personal.PauseWhenAway {
		cursor = now.UnixMilli()
	}
	weights := map[string]float64{}
	for _, i := range c.Personal.Ingredients {
		if i.Enabled && i.Share > 0 {
			if i.Kind == "collections" {
				for _, key := range i.Collections {
					weights["collection:"+key.String()] = i.Share
				}
			} else {
				weights[i.Kind] = i.Share
			}
		}
	}
	picks, err := s.o.Picker.Picks(ctx, u, weights, 500)
	if err != nil {
		return err
	}

	lengths := s.pickLengths(ctx, picks)
	safe := picks[:0]
	for _, p := range picks {
		if p.Title != nil && lengths[p.Title.Key] > 0 {
			title := *p.Title
			title.Runtime = lengths[title.Key]
			p.Title = &title
		}
		if p.Title != nil && s.allowed(ctx, u, c, &Programme{Item: itemFromTitle(*p.Title)}) {
			safe = append(safe, p)
		}
	}
	// Picking may wait for the home model. Freeze against the clock after
	// that wait, so the next thirty minutes cannot move during a slow build.
	if c.Personal.PauseWhenAway {
		cursor = s.personalCursor(k, cursor, s.o.Now())
	} else {
		cursor = s.o.Now().UnixMilli()
	}
	ps := composePersonal(c, old.programmes, safe, time.UnixMilli(cursor))
	b, err := json.Marshal(ps)
	if err != nil {
		return err
	}
	records := s.personalIndexRecords(ctx, personalIndexed(ps, time.UnixMilli(cursor)))
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	day := time.UnixMilli(cursor).In(zoneOf(c.Timezone)).Format("2006-01-02")
	result, err := tx.ExecContext(ctx, `INSERT INTO livetv_personal(viewer_id,channel_id,day,rundown,cursor_ms,built_at) VALUES(?,?,?,?,?,?) ON CONFLICT(viewer_id,channel_id,day) DO UPDATE SET rundown=excluded.rundown,built_at=excluded.built_at WHERE livetv_personal.built_at=?`, u.ID, c.ID, time.UnixMilli(cursor).In(zoneOf(c.Timezone)).Format("2006-01-02"), b, cursor, now.UnixMilli(), old.built.UnixMilli())
	if err == nil {
		if n, _ := result.RowsAffected(); n == 0 {
			return nil
		}
	}
	if err != nil {
		return err
	}
	if err = s.indexPersonal(ctx, tx, u.ID, c.ID, day, records); err != nil {
		return err
	}
	// Readers take the newest day; earlier days' rundowns are dead copies.
	if _, err = tx.ExecContext(ctx, `DELETE FROM livetv_personal WHERE viewer_id=? AND channel_id=? AND day<>?`, u.ID, c.ID, day); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if err = s.prunePersonalIndex(ctx, u.ID, c.ID, day); err != nil {
		s.o.Logger.Debug("personal index prune failed", "viewer", u.ID, "channel", c.ID, "error", err)
		err = nil
	}

	if err == nil {
		s.personalMu.Lock()
		if s.personalRecipes == nil {
			s.personalRecipes = map[personalKey]string{}
		}
		s.personalRecipes[k] = string(fingerprint)
		s.personalMu.Unlock()
		s.personalPlanned(u.ID, now)
	}
	return err
}

// pickLengths are the real lengths of what a personal channel can air, as far as
// they are known. The channel is built without them if they can't be read.
func (s *Service) pickLengths(ctx context.Context, picks []core.PersonalPick) map[core.RatingKey]time.Duration {
	known, err := s.titleFacts(ctx)
	if err != nil {
		s.o.Logger.Debug("title lengths not read for a personal channel", "error", err)
		return nil
	}
	items, out := map[core.RatingKey]Item{}, map[core.RatingKey]time.Duration{}
	for _, p := range picks {
		if p.Title != nil && p.Title.Runtime > 0 {
			items[p.Title.Key] = itemFromTitle(*p.Title)
			out[p.Title.Key] = known[p.Title.Key].length
		}
	}
	if s.o.FileLengths == nil {
		return out
	}
	files, _, err := s.o.FileLengths(ctx, slices.Sorted(maps.Keys(items)), time.Time{})
	if err != nil {
		s.o.Logger.Debug("file lengths not read for a personal channel", "error", err)
	}
	for key, copies := range files {
		if length, ok := lengthOf(items[key], copies); ok && !known[key].played {
			out[key] = length
		}
	}
	return out
}

// personalPlanned tells a viewer's apps that the plan of a personal channel changed.
func (s *Service) personalPlanned(viewer int64, now time.Time) {
	s.personalMu.Lock()
	if s.personalLineup == nil {
		s.personalLineup = map[int64]time.Time{}
	}
	if !now.After(s.personalLineup[viewer]) {
		now = s.personalLineup[viewer].Add(time.Second)
	}
	s.personalLineup[viewer] = now
	s.personalMu.Unlock()
	s.noteGuideWarmed()
	if s.o.PersonalChanged != nil {
		s.o.PersonalChanged(viewer)
	}
}

// movePersonal gives a title that is on air or about to start on a personal
// channel its real length. What was planned behind it follows.
func (s *Service) movePersonal(ctx context.Context, c Channel, airing Programme, length time.Duration) error {
	u := c.personalViewer
	k := personalKey{u.ID, c.ID}
	old, err := s.readPersonal(ctx, k)
	if err != nil {
		return err
	}
	start := airing.Start.Add(-s.personalGuideShift(c, u, old.cursor))
	at := slices.IndexFunc(old.programmes, func(p Programme) bool {
		return p.Item.Key == airing.Item.Key && sameLength(p.Start.Sub(start), 0, time.Second)
	})
	if at < 0 {
		return nil
	}
	ps := slices.Clone(old.programmes)
	end := ps[at].Start.Add(length)
	ps[at].End, ps[at].Item.DurationMS = end, length.Milliseconds()
	for i := at + 1; i < len(ps); i++ {
		runs := ps[i].End.Sub(ps[i].Start)
		ps[i].Start, ps[i].End, ps[i].ID = end, end.Add(runs), fmt.Sprintf("%s-%d", c.ID, end.UnixMilli())
		end = ps[i].End
	}
	data, err := json.Marshal(ps)
	if err != nil {
		return err
	}
	records := s.personalIndexRecords(ctx, personalIndexed(ps, time.UnixMilli(old.cursor)))
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var day string
	err = tx.QueryRowContext(ctx, `UPDATE livetv_personal SET rundown=? WHERE viewer_id=? AND channel_id=? AND built_at=? RETURNING day`, data, u.ID, c.ID, old.built.UnixMilli()).Scan(&day)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // planned anew meanwhile
	}
	if err != nil {
		return err
	}
	if err := s.indexPersonal(ctx, tx, u.ID, c.ID, day, records); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.personalPlanned(u.ID, s.o.Now())
	return nil
}

func (s *Service) personalProgrammes(ctx context.Context, c Channel, u *core.User, from, until time.Time) ([]Programme, error) {
	s.demandPersonalReadiness(c, u)
	ps, err := s.personalProgrammesLimit(ctx, c, u, from, until, 0)
	return s.readyProgrammes(c, ps), err
}
func (s *Service) personalProgrammesLimit(ctx context.Context, c Channel, u *core.User, from, until time.Time, limit int) ([]Programme, error) {
	out := []Programme{}
	if u == nil || u.ID <= 0 || s.o.Picker == nil {
		return out, nil
	}
	if guide, ok := ctx.Value(exportPersonalGuideKey{}).(exportPersonalGuide); ok && guide.viewerID == u.ID {
		rows := guide.channels[c.ID]
		first := sort.Search(len(rows), func(i int) bool { return rows[i].Start.After(from) })
		if first > 0 {
			first--
		}
		for _, p := range rows[first:] {
			if !p.Start.Before(until) || (limit > 0 && len(out) >= limit) {
				break
			}
			if p.End.After(from) {
				out = append(out, p)
			}
		}
		return out, nil
	}
	var cursorMS int64
	var day string
	err := s.o.DB.QueryRowContext(ctx, `SELECT day,cursor_ms FROM livetv_personal WHERE viewer_id=? AND channel_id=? ORDER BY built_at DESC LIMIT 1`, u.ID, c.ID).Scan(&day, &cursorMS)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errVirtualGuidePreparing
	}
	if err != nil {
		return nil, err
	}
	shift := s.personalGuideShift(c, u, cursorMS)

	// Seek the latest start at/before the requested window, then scan only
	// overlapping/future rows. The primary key bounds work by returned output.
	query := `SELECT data FROM livetv_personal_programmes WHERE viewer_id=? AND channel_id=? AND day=? AND start_ms>=COALESCE((SELECT MAX(start_ms) FROM livetv_personal_programmes WHERE viewer_id=? AND channel_id=? AND day=? AND start_ms<=?),?) AND start_ms<? AND end_ms>? ORDER BY start_ms`
	args := []any{u.ID, c.ID, day, u.ID, c.ID, day, from.Add(-shift).UnixMilli(), from.Add(-shift).UnixMilli(), until.Add(-shift).UnixMilli(), from.Add(-shift).UnixMilli()}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.o.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		if err = rows.Scan(&b); err != nil {
			return nil, err
		}
		p, err := decodePersonalProgramme(b, c.ID, u.ID, shift)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

func (s *Service) enabledPersonalChannels(ctx context.Context) ([]Channel, error) {
	cs, err := s.virtualChannels(ctx)
	if err != nil {
		return nil, err
	}
	var out []Channel
	for _, c := range cs {
		if c.Personal != nil && c.Enabled {
			out = append(out, c)
		}
	}
	return out, nil
}

func (s *Service) personalLoop() {
	defer s.wg.Done()

	if source, ok := s.o.State.(interface {
		Subscribe(func(state.Event)) func()
	}); ok {
		unsub := source.Subscribe(func(e state.Event) { s.PersonalChanged(e.UserID) })
		defer unsub()
	}
	timer := time.NewTimer(time.Second)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()
	next := time.Time{}
	for {
		now := s.o.Now()
		clockActive := s.advancePersonal(now)
		personal, err := s.enabledPersonalChannels(s.serviceContext())
		personal = s.demandedVirtualChannels(personal, now, false)
		hasPersonal := err == nil && len(personal) > 0
		if hasPersonal && !now.Before(next) {
			next = now.Add(time.Minute)
			users, err := s.o.Users.Users(s.serviceContext())
			if err == nil {
				for _, u := range users {
					for _, c := range personal {
						c = s.personalChannel(s.serviceContext(), c, &u)
						if !s.allowed(s.serviceContext(), &u, c, nil) {
							continue
						}
						if err := s.buildPersonal(s.serviceContext(), c, &u); err != nil {
							s.o.Logger.Debug("personal rundown build failed", "viewer", u.ID, "channel", c.ID, "error", err)
						}
						if c.Look != nil && s.o.Graphics != nil && len(s.recentlyWatched()) > 0 {
							r, err := s.readPersonal(s.serviceContext(), personalKey{u.ID, c.ID})
							if err == nil {
								for _, p := range r.programmes {
									if p.Start.UnixMilli() <= r.cursor && p.End.UnixMilli() > r.cursor {
										minutes := (r.cursor - p.Start.UnixMilli()) / 60000
										p.Item.Slate = "welcome"
										p.Item.Summary = strconv.FormatInt(minutes, 10)
										s.o.Graphics.Ensure(s.serviceContext(), s.clipRequest(c, p))
										break
									}
								}
							}
						}
					}
				}
			}
		}
		var wait time.Duration
		switch {
		case clockActive:
			wait = time.Second
		case hasPersonal && (s.virtualGuideActive(s.o.Now()) || len(s.recentlyWatched()) > 0):
			wait = max(time.Second, next.Sub(s.o.Now()))
		}
		if wait <= 0 {
			select {
			case <-s.serviceContext().Done():
				return
			case <-s.personalWake:
				next = time.Time{}
				continue
			}
		}
		timer.Reset(wait)
		select {
		case <-s.serviceContext().Done():
			return
		case <-timer.C:
		case <-s.personalWake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			next = time.Time{}
		}
	}
}

func (s *Service) advancePersonal(now time.Time) bool {
	active := map[personalKey]bool{}
	s.mu.Lock()
	for _, ss := range s.sessions {
		if ss.info.Channel.Personal != nil && ss.info.Channel.Personal.PauseWhenAway {
			active[personalKey{ss.info.UserID, ss.info.Channel.ID}] = true
		}
	}
	s.mu.Unlock()
	s.personalMu.Lock()
	defer s.personalMu.Unlock()
	if len(active) == 0 && len(s.personalClocks) == 0 {
		return false
	}
	if s.personalClocks == nil {
		s.personalClocks = map[personalKey]*personalClock{}
	}
	for k := range active {
		if s.personalClocks[k] == nil {
			r, err := s.readPersonal(s.serviceContext(), k)
			if err == nil {
				s.personalClocks[k] = &personalClock{cursor: r.cursor, at: now, timeAway: now}
			}
		}
	}
	anyActive := false
	for k, clock := range s.personalClocks {
		if !clock.active {
			continue
		}
		if clock.active && now.After(clock.welcomeUntil) {
			start := clock.at
			if clock.welcomeUntil.After(start) {
				start = clock.welcomeUntil
			}
			clock.cursor += now.UnixMilli() - start.UnixMilli()
		}
		left := clock.active && !active[k]
		if left {
			clock.timeAway = now
		}
		clock.active = active[k]
		if clock.active {
			anyActive = true
		}
		clock.at = now
		if left || now.Sub(clock.saved) >= personalClockSave {
			clock.saved = now
			_, _ = s.o.DB.ExecContext(s.serviceContext(), `UPDATE livetv_personal SET cursor_ms=?,away_ms=? WHERE viewer_id=? AND channel_id=?`, clock.cursor, now.UnixMilli(), k.viewer, k.channel)
		}
	}
	return anyActive
}

func (s *Service) beginPersonal(c Channel, u *core.User) {
	if c.Personal == nil || !c.Personal.PauseWhenAway || u == nil {
		return
	}
	k := personalKey{u.ID, c.ID}
	now := s.o.Now()
	r, err := s.readPersonalClock(s.serviceContext(), k)
	if err != nil {
		return
	}
	s.personalMu.Lock()
	if s.personalClocks == nil {
		s.personalClocks = map[personalKey]*personalClock{}
	}
	clock := s.personalClocks[k]
	if clock == nil {
		var away int64
		_ = s.o.DB.QueryRowContext(s.serviceContext(), `SELECT away_ms FROM livetv_personal WHERE viewer_id=? AND channel_id=?`, u.ID, c.ID).Scan(&away)
		clock = &personalClock{cursor: r.cursor}
		if away > 0 {
			clock.timeAway = time.UnixMilli(away)
		}
		s.personalClocks[k] = clock
	}
	if clock.active {
		s.personalMu.Unlock()
		return
	}
	clock.at = now
	clock.active = true
	if !clock.timeAway.IsZero() && now.Sub(clock.timeAway) > 10*time.Minute && c.Look != nil && s.o.Graphics != nil {
		if d, ok := s.o.Graphics.Duration(c.Look.LookID, "welcome"); ok && d > 0 {
			clock.welcomeUntil = now.Add(d)
		}
	}
	s.personalMu.Unlock()
	s.wakePersonalLoop()
}
func (s *Service) endPersonal(c Channel, viewer int64) {
	if c.Personal == nil || !c.Personal.PauseWhenAway {
		return
	}
	// Another session for the same viewer keeps their clock running.
	s.mu.Lock()
	active := false
	for _, ss := range s.sessions {
		if ss.info.UserID == viewer && ss.info.Channel.ID == c.ID {
			ss.mu.Lock()
			active = active || !ss.closed
			ss.mu.Unlock()
		}
	}
	s.mu.Unlock()
	if active {
		return
	}
	now := s.o.Now()
	k := personalKey{viewer, c.ID}
	s.personalMu.Lock()
	defer s.personalMu.Unlock()
	clock := s.personalClocks[k]
	if clock == nil || !clock.active {
		return
	}
	if now.After(clock.welcomeUntil) {
		start := clock.at
		if clock.welcomeUntil.After(start) {
			start = clock.welcomeUntil
		}
		clock.cursor += now.UnixMilli() - start.UnixMilli()
	}
	clock.active = false
	clock.timeAway = now
	clock.at = now
	_, _ = s.o.DB.ExecContext(s.serviceContext(), `UPDATE livetv_personal SET cursor_ms=?,away_ms=? WHERE viewer_id=? AND channel_id=?`, clock.cursor, now.UnixMilli(), viewer, c.ID)
}
func (s *Service) personalWelcome(c Channel, now time.Time) (Programme, bool) {
	if c.Personal == nil || c.personalViewer == nil {
		return Programme{}, false
	}
	k := personalKey{c.personalViewer.ID, c.ID}
	s.personalMu.Lock()
	clock := s.personalClocks[k]
	if clock == nil || !clock.active || !now.Before(clock.welcomeUntil) {
		s.personalMu.Unlock()
		return Programme{}, false
	}
	end, cursor := clock.welcomeUntil, clock.cursor
	s.personalMu.Unlock()
	r, err := s.readPersonal(s.serviceContext(), k)
	if err != nil {
		return Programme{}, false
	}
	for _, p := range r.programmes {
		if p.Start.UnixMilli() <= cursor && p.End.UnixMilli() > cursor {
			resumeMinutes := (cursor - p.Start.UnixMilli()) / 60000
			p.ID = "welcome-" + c.ID + "-" + strconv.FormatInt(end.UnixMilli(), 10)
			p.Start = now
			if c.Look != nil {
				if d, ok := s.o.Graphics.Duration(c.Look.LookID, "welcome"); ok {
					p.Start = end.Add(-d)
				}
			}
			p.End = end
			p.Item.Slate = "welcome"
			p.Item.Summary = strconv.FormatInt(resumeMinutes, 10)
			p.Item.Key = 0
			return p, true
		}
	}
	return Programme{}, false
}

// PersonalChanged invalidates only this viewer; recomposition remains throttled.
func (s *Service) PersonalChanged(viewer int64) {
	s.personalMu.Lock()
	if s.personalDirty == nil {
		s.personalDirty = map[int64]uint64{}
	}
	s.personalDirty[viewer]++
	s.personalMu.Unlock()
	s.wakePersonalLoop()
}

func personalItem(t core.Title) Item {
	it := itemFromTitle(t)
	it.MediaType = string(t.Type)
	it.Genres = t.Genres
	it.Art = t.BackdropPath
	it.ShowTitle = t.ShowTitle
	if t.Type == core.TypeEpisode {
		it.EpisodeTitle = t.Title
	}
	return it
}

func (s *Service) personalCursor(k personalKey, cursor int64, now time.Time) int64 {
	s.personalMu.Lock()
	defer s.personalMu.Unlock()
	if clock := s.personalClocks[k]; clock != nil {
		cursor = clock.cursor
		if clock.active && now.After(clock.welcomeUntil) {
			start := clock.at
			if clock.welcomeUntil.After(start) {
				start = clock.welcomeUntil
			}
			cursor += now.UnixMilli() - start.UnixMilli()
		}
	}
	return cursor
}

func (s *Service) personalGuideShift(c Channel, u *core.User, cursorMS int64) time.Duration {
	shift := time.Duration(0)
	if c.Personal.PauseWhenAway {
		now := s.o.Now()
		k := personalKey{u.ID, c.ID}
		s.personalMu.Lock()
		if clock := s.personalClocks[k]; clock != nil && clock.active && now.Before(clock.welcomeUntil) {
			// The programme begins after welcome, not at each planner refresh.
			now = clock.welcomeUntil
		}
		s.personalMu.Unlock()
		cursor := s.personalCursor(k, cursorMS, now)
		shift = time.Duration(now.UnixMilli()-cursor) * time.Millisecond
	}

	return shift
}

func decodePersonalProgramme(data []byte, channelID string, viewerID int64, shift time.Duration) (Programme, error) {
	var record personalProgrammeRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return Programme{}, err
	}
	p := record.Programme
	p.readinessViewer = viewerID
	p.policyTag = &broadcastPolicyTag{programme: p, title: record.Title, catalog: record.Catalog}
	p.Start = p.Start.Add(shift)
	p.End = p.End.Add(shift)
	p.ID = fmt.Sprintf("%s-%d", channelID, p.Start.UnixMilli())
	return p, nil
}
