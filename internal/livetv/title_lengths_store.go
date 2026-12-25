package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// A row says how long a title is on a channel for every start from from_ms on.
	// The note is the time for commercials behind it.
	// Rows without a channel are what Ether knows about a title; they count
	// nowhere until they are given to a channel. title_key 0 stores a channel's
	// loopPlace, with the index as length_ms and the order as note, and without a
	// channel the generation of the table. title_key givenMark says that a channel
	// has had its first lengths, and other keys below 0 see noteOpened.
	const table = `CREATE TABLE livetv_title_lengths (
		channel_id TEXT NOT NULL, title_key BIGINT NOT NULL, from_ms BIGINT NOT NULL,
		length_ms BIGINT NOT NULL, note TEXT NOT NULL DEFAULT '',
		PRIMARY KEY(channel_id, title_key, from_ms))`
	store.Register("livetv", 44, table+` WITHOUT ROWID;`)
	store.RegisterDialect("livetv", 44, store.Postgres, table+`;`)
}

const (
	// Lengths that nobody needs any more go: the guide, catch-up and the rules
	// against repeats look back less far.
	lengthsKept        = 9 * 24 * time.Hour
	lengthsKeptRepeats = 75 * 24 * time.Hour
	// shortestTitle keeps a plan moving when a title could not be shown at all.
	shortestTitle = time.Second
)

// lengthsCache holds every channel's lengths at one generation of the table.
type lengthsCache struct {
	reading sync.Mutex // held by whoever reads them; nobody else waits for it
	last    atomic.Pointer[knownLengths]
}

type knownLengths struct {
	generation int64
	epoch      int64 // the channel epoch at which the generation was last read
	channels   map[string]*titleLengths
}

// channelLengths are a channel's lengths at a channel epoch, which every change
// of them advances.
func (s *Service) channelLengths(ctx context.Context, id string, epoch int64) (*titleLengths, error) {
	c := &s.lengths
	if last := c.last.Load(); last != nil && epoch <= last.epoch {
		return last.channels[id], nil
	}
	c.reading.Lock()
	defer c.reading.Unlock()
	last := c.last.Load()
	if last != nil && epoch <= last.epoch {
		return last.channels[id], nil
	}
	next := knownLengths{epoch: epoch}
	err := s.o.DB.QueryRowContext(ctx, `SELECT length_ms FROM livetv_title_lengths WHERE channel_id='' AND title_key=0 AND from_ms=0`).Scan(&next.generation)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if last != nil && next.generation == last.generation {
		next.channels = last.channels
	} else if next.channels, err = readChannelLengths(ctx, s.o.DB, ""); err != nil {
		return nil, err
	}
	c.last.Store(&next)
	return next.channels[id], nil
}

// knownChannelLengths is channelLengths as last read. It asks no database and
// waits for nobody who does: its callers can hold a transaction.
func (s *Service) knownChannelLengths(id string) *titleLengths {
	if last := s.lengths.last.Load(); last != nil {
		return last.channels[id]
	}
	return nil
}

const givenMark = -1

func (s *Service) markGiven(ctx context.Context, id string, commercials int64) error {
	_, err := s.o.DB.ExecContext(ctx, `INSERT INTO livetv_title_lengths(channel_id,title_key,from_ms,length_ms) VALUES(?,?,0,?)
		ON CONFLICT(channel_id,title_key,from_ms) DO UPDATE SET length_ms=excluded.length_ms`, id, givenMark, commercials)
	return err
}

// givenLengths are the channels that had their first lengths, with commercialsOf then.
func (s *Service) givenLengths(ctx context.Context) (map[string]int64, error) {
	rows, err := s.o.DB.QueryContext(ctx, `SELECT channel_id,length_ms FROM livetv_title_lengths WHERE title_key=?`, givenMark)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var commercials int64
		if err := rows.Scan(&id, &commercials); err != nil {
			return nil, err
		}
		out[id] = commercials
	}
	return out, rows.Err()
}

type lengthsReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// readChannelLengths reads the lengths of one channel, or of all with no id.
func readChannelLengths(ctx context.Context, db lengthsReader, id string) (map[string]*titleLengths, error) {
	rows, err := db.QueryContext(ctx, `SELECT channel_id,title_key,from_ms,length_ms,note FROM livetv_title_lengths
		WHERE channel_id<>'' AND title_key>=0 AND (channel_id=? OR ?='') ORDER BY channel_id,title_key,from_ms`, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*titleLengths{}
	var current string
	lengths, places, count := map[core.RatingKey][]titleLength{}, []loopPlace(nil), int64(0)
	finish := func() {
		if len(lengths) > 0 {
			out[current] = newTitleLengths(lengths, places, strconv.FormatInt(count, 36))
		}
		lengths, places, count = map[core.RatingKey][]titleLength{}, nil, 0
	}
	for rows.Next() {
		var channel, note string
		var key, from, length int64
		if err := rows.Scan(&channel, &key, &from, &length, &note); err != nil {
			return nil, err
		}
		if channel != current {
			finish()
			current = channel
		}
		count = count*1099511628211 ^ key ^ from ^ length<<20 // what the rows say, in order
		if key == 0 {
			places = append(places, loopPlace{from, int(length), note})
		} else if length == 0 || length >= shortestTitle.Milliseconds() {
			fill, _ := strconv.ParseInt(note, 10, 64)
			count = count*1099511628211 ^ fill
			lengths[core.RatingKey(key)] = append(lengths[core.RatingKey(key)], titleLength{from, length, fill})
		}
	}
	finish()
	return out, rows.Err()
}

// setLengths makes lengths count on a channel for every title that starts at or
// after a moment, and returns the first such start.
func (s *Service) setLengths(ctx context.Context, id string, at time.Time, lengths map[core.RatingKey]time.Duration) (time.Time, error) {
	return s.storeLengths(ctx, id, at, lengths, false)
}

// storeLengths is setLengths. For once it counts for that one start alone, for a
// title that could not be shown whole.
func (s *Service) storeLengths(ctx context.Context, id string, at time.Time, lengths map[core.RatingKey]time.Duration, once bool) (time.Time, error) {
	dressed, err := s.Channel(ctx, id)
	if err != nil {
		return time.Time{}, err
	}
	s.ensureChannelReels(ctx, dressed)
	dressed = s.graphicsChannel(dressed) // before the transaction: this takes locks
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	if err := s.lockChannelWriter(ctx, tx); err != nil {
		return time.Time{}, err
	}
	var raw []byte
	var c Channel
	if err := tx.QueryRowContext(ctx, `SELECT data FROM livetv_channels WHERE id=?`, id).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, core.ErrNotFound
	} else if err != nil {
		return time.Time{}, err
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return time.Time{}, err
	}
	stored, err := readChannelLengths(ctx, tx, id)
	if err != nil {
		return time.Time{}, err
	}
	c.ID, c.lengths = id, stored[id]
	const put = `INSERT INTO livetv_title_lengths(channel_id,title_key,from_ms,length_ms,note) VALUES(?,?,?,?,?)
		ON CONFLICT(channel_id,title_key,from_ms) DO UPDATE SET length_ms=excluded.length_ms,note=excluded.note`
	cut := s.o.Now().Add(-lengthsKeptRepeats)
	if ordered, epoch, ok := endlessLoop(c); ok {
		start, index := c.lengths.loopFrom(ordered, epoch, at)
		at, cut = start, s.o.Now().Add(-lengthsKept)
		if _, err := tx.ExecContext(ctx, put, id, 0, at.UnixMilli(), index, loopOrder(ordered)); err != nil {
			return time.Time{}, err
		}
		// A change that is planned for later finds the list somewhere else now.
		if _, err := tx.ExecContext(ctx, `DELETE FROM livetv_title_lengths WHERE channel_id=? AND title_key=0 AND from_ms>?`, id, at.UnixMilli()); err != nil {
			return time.Time{}, err
		}
		// The plan begins at the last place before the cut. What counted before it
		// is no longer asked for.
		var kept sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(from_ms) FROM livetv_title_lengths WHERE channel_id=? AND title_key=0 AND from_ms<=?`, id, cut.UnixMilli()).Scan(&kept); err != nil {
			return time.Time{}, err
		}
		cut = time.UnixMilli(kept.Int64)
		if _, err := tx.ExecContext(ctx, `DELETE FROM livetv_title_lengths WHERE channel_id=? AND title_key=0 AND from_ms<?`, id, cut.UnixMilli()); err != nil {
			return time.Time{}, err
		}
	}
	titles := c.titles()
	for key, length := range lengths {
		if length != 0 {
			length = max(length, shortestTitle)
		}
		title, ok := titles[key]
		fill := c.lengths.fill(key, at)
		if once || length == 0 {
			fill = 0 // the next one follows
		} else if f, known := dressed.titleFill(title, length); known {
			fill = f
		}
		if _, err := tx.ExecContext(ctx, put, id, int64(key), at.UnixMilli(), length.Milliseconds(), fillNote(fill)); err != nil {
			return time.Time{}, err
		}
		if once && ok {
			next := at.Add(time.Millisecond)
			if _, err := tx.ExecContext(ctx, put, id, int64(key), next.UnixMilli(), c.lengths.at(title, next).DurationMS, fillNote(c.lengths.fill(key, next))); err != nil {
				return time.Time{}, err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM livetv_title_lengths AS old WHERE channel_id=? AND title_key<>0 AND EXISTS(
		SELECT 1 FROM livetv_title_lengths later WHERE later.channel_id=old.channel_id AND later.title_key=old.title_key AND later.from_ms>old.from_ms AND later.from_ms<=?)`, id, cut.UnixMilli()); err != nil {
		return time.Time{}, err
	}
	// Weekly places of series behind this moment were worked out without them.
	if _, err := tx.ExecContext(ctx, `DELETE FROM livetv_strip_checkpoints WHERE channel_id=? AND day>?`, id, at.Unix()); err != nil {
		return time.Time{}, err
	}
	if err := lengthsChanged(ctx, tx); err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, fmt.Errorf("store title lengths: %w", err)
	}
	return at, nil
}

// fillNote is the note of a length with time for commercials behind it.
func fillNote(fill time.Duration) string {
	if fill <= 0 {
		return ""
	}
	return strconv.FormatInt(fill.Milliseconds(), 10)
}

// lengthsChanged tells every node, as a saved channel does.
func lengthsChanged(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_title_lengths(channel_id,title_key,from_ms,length_ms) VALUES('',0,0,1)
		ON CONFLICT(channel_id,title_key,from_ms) DO UPDATE SET length_ms=livetv_title_lengths.length_ms+1`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE livetv_channel_epoch SET generation=generation+1 WHERE id=1`)
	return err
}

// endlessLoop is the list of a channel that plays it over and over from its
// epoch, as weeklySchedule does.
func endlessLoop(c Channel) (ordered []Item, epoch time.Time, ok bool) {
	if len(c.Blocks) > 0 || !epochCalendar(c) || c.Look != nil && c.Look.Placement == "insert" || len(c.Items) == 0 {
		return nil, time.Time{}, false
	}
	epoch = c.Epoch
	if epoch.IsZero() {
		epoch = time.Unix(0, 0).UTC()
	}
	return segment{shuffle: c.Shuffle}.order(c.Items, nil, c.Seed, 0), epoch, true
}

// loopFrom is the first title of an endless loop that starts at or after a moment.
func (l *titleLengths) loopFrom(ordered []Item, epoch, at time.Time) (time.Time, int) {
	cursor, next := l.loopStart(ordered, epoch, at)
	walkLoop(l, ordered, cursor, next, at, func(item Item, start time.Time, index int) (time.Time, bool) {
		cursor, next = start, index
		return start.Add(time.Duration(item.DurationMS)*time.Millisecond + l.fill(item.Key, start)), start.Before(at)
	})
	return cursor, next
}

// titleFact is what Ether knows about a title, for every channel.
type titleFact struct {
	length time.Duration
	voice  time.Duration // of one copy, which another one has to confirm
	copy   string        // the release that said it
	played bool          // it was seen on a channel, not only read from a file
	rests  time.Time     // no file of it could be measured, and none is until then
	failed int           // so often
}

// fileVoice is what a single file of the owner's says, and no release.
const fileVoice = "file"

const (
	factLength = iota // the from_ms of a title's rows without a channel
	factVoice
	factRests // until length_ms, with the failures as note
)

func (s *Service) titleFacts(ctx context.Context) (map[core.RatingKey]titleFact, error) {
	rows, err := s.o.DB.QueryContext(ctx, `SELECT title_key,from_ms,length_ms,note FROM livetv_title_lengths WHERE channel_id='' AND title_key<>0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[core.RatingKey]titleFact{}
	for rows.Next() {
		var key, what, length int64
		var note string
		if err := rows.Scan(&key, &what, &length, &note); err != nil {
			return nil, err
		}
		fact := out[core.RatingKey(key)]
		if d := time.Duration(length) * time.Millisecond; what == factRests {
			fact.rests = time.UnixMilli(length)
			fact.failed, _ = strconv.Atoi(note)
		} else if what == factVoice {
			fact.voice, fact.copy = d, note
		} else {
			fact.length, fact.played = d, note == "played"
		}
		out[core.RatingKey(key)] = fact
	}
	return out, rows.Err()
}

// keepFileLengths stores what files say, except where a channel saw better.
func (s *Service) keepFileLengths(ctx context.Context, wanted map[core.RatingKey]Item, known map[core.RatingKey]titleFact, found map[core.RatingKey][]time.Duration) error {
	learned := map[core.RatingKey]titleFact{}
	for key, copies := range found {
		length, ok := lengthOf(wanted[key], copies)
		fact := known[key]
		if !ok && len(copies) == 1 && fact.length == 0 && (fact.voice == 0 || fact.copy == fileVoice) && copies[0] >= shortestTitle && !sameLength(copies[0], fact.voice, lengthTolerance) {
			fact.voice, fact.copy = copies[0], fileVoice
			learned[key] = fact
			continue
		}
		if !ok || fact.played || fact.length > 0 && sameLength(length, fact.length, lengthTolerance) {
			continue
		}
		fact.length = length
		learned[key] = fact
	}
	all := maps.Clone(known)
	maps.Copy(all, learned)
	for _, key := range showsProportion(wanted, all) {
		fact := all[key]
		fact.length = fact.voice
		learned[key] = fact
	}
	// A large library goes in pieces, so that other writers get their turn.
	for keys := range slices.Chunk(slices.Collect(maps.Keys(learned)), 500) {
		part := map[core.RatingKey]titleFact{}
		for _, key := range keys {
			part[key] = learned[key]
		}
		if err := s.keepFacts(ctx, known, part); err != nil {
			return err
		}
	}
	return nil
}

// restTitle leaves a title's files alone for a day when they could not be
// measured, and for a week after another time.
func (s *Service) restTitle(ctx context.Context, known map[core.RatingKey]titleFact, key core.RatingKey) error {
	fact := known[key]
	pause := 24 * time.Hour
	if fact.failed++; fact.failed > 1 {
		pause = 7 * 24 * time.Hour
	}
	fact.rests = s.o.Now().Add(pause)
	known[key] = fact
	_, err := s.o.DB.ExecContext(ctx, `INSERT INTO livetv_title_lengths(channel_id,title_key,from_ms,length_ms,note) VALUES('',?,?,?,?)
		ON CONFLICT(channel_id,title_key,from_ms) DO UPDATE SET length_ms=excluded.length_ms,note=excluded.note`,
		int64(key), factRests, fact.rests.UnixMilli(), strconv.Itoa(fact.failed))
	return err
}

func (s *Service) keepFacts(ctx context.Context, known, learned map[core.RatingKey]titleFact) error {
	if len(learned) == 0 {
		return nil
	}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const put = `INSERT INTO livetv_title_lengths(channel_id,title_key,from_ms,length_ms,note) VALUES('',?,?,?,?)
		ON CONFLICT(channel_id,title_key,from_ms) DO UPDATE SET length_ms=excluded.length_ms,note=excluded.note`
	for key, fact := range learned {
		note := ""
		if fact.played {
			note = "played"
		}
		if fact.length > 0 {
			if _, err := tx.ExecContext(ctx, put, int64(key), factLength, fact.length.Milliseconds(), note); err != nil {
				return err
			}
		}
		if fact.voice > 0 {
			if _, err := tx.ExecContext(ctx, put, int64(key), factVoice, fact.voice.Milliseconds(), fact.copy); err != nil {
				return err
			}
		}
		if known != nil {
			known[key] = fact
		}
	}
	return tx.Commit()
}

// learnLength keeps the length of a copy that opened on a channel, and reports
// whether it is the title's.
func (s *Service) learnLength(ctx context.Context, item Item, length time.Duration, release string) (bool, error) {
	facts, err := s.titleFacts(ctx)
	if err != nil {
		return false, err
	}
	fact := facts[item.Key]
	switch {
	case fact.played && sameLength(fact.length, length, copyTolerance):
		return true, nil // another copy of the same
	case plausibleLength(item, length), fact.voice > 0 && fact.copy != release && fact.copy != fileVoice && sameLength(fact.voice, length, lengthTolerance):
		fact.length, fact.played = length, true
	case fact.copy == fileVoice && sameLength(fact.voice, length, lengthTolerance):
		return false, nil // it can be the same file
	default:
		fact.voice, fact.copy = length, release
		return false, s.keepFacts(ctx, nil, map[core.RatingKey]titleFact{item.Key: fact})
	}
	return true, s.keepFacts(ctx, nil, map[core.RatingKey]titleFact{item.Key: fact})
}
