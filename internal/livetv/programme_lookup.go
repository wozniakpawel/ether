package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// ProgrammeByGUID resolves a programme independently of the guide's response
// cap. Imported airings need only their channel and start time for matching.
func (s *Service) ProgrammeByGUID(ctx context.Context, viewer *core.User, guid string, from, until time.Time, channelIDs []string) (Programme, error) {
	if !s.Enabled() {
		return Programme{}, core.ErrNotFound
	}
	ctx, policy, err := s.withPolicy(ctx, viewer)
	if err != nil {
		return Programme{}, err
	}
	channels, err := s.allChannels(ctx)
	if err != nil {
		return Programme{}, err
	}
	matches := func(id string) bool {
		wireID, err := ids.StringGUID(ids.Programme, id)
		return err == nil && wireID == guid
	}
	var found Programme
	consider := func(c Channel, p Programme) error {
		if !s.allowedProgramme(ctx, viewer, c, &p) {
			return nil
		}
		allowed, err := s.filterAllowedChannels(ctx, viewer, policy, []Channel{c})
		if err != nil || len(allowed) == 0 {
			return err
		}
		if found.ID != "" {
			return core.ErrUnauthorized
		}
		found = p
		return nil
	}
	imported := make(map[guideKey][]Channel)
	var virtual []Channel
	for _, c := range channels {
		if (len(channelIDs) != 0 && !slices.Contains(channelIDs, c.ID)) || !s.audienceAllowed(ctx, viewer, c) {
			continue
		}
		if c.Kind == "virtual" {
			virtual = append(virtual, c)
		} else if c.GuideID != "" {
			key := guideKey{guideSource(c), c.GuideID}
			imported[key] = append(imported[key], c)
		}
	}
	if len(imported) > 0 {
		if err := s.matchImportedProgrammes(ctx, imported, from, until, matches, consider); err != nil {
			return Programme{}, err
		}
	}
	// Imported matches don't depend on unrelated virtual schedules being ready.
	if found.ID != "" {
		return found, nil
	}
	if len(virtual) == 0 {
		return Programme{}, core.ErrNotFound
	}
	ctx, err = s.withVirtualGuide(ctx, virtual)
	if err != nil {
		return Programme{}, err
	}
	for _, c := range virtual {
		start, end := from, until
		if c.Personal == nil {
			s.virtualGuide.mu.RLock()
			entry := s.virtualGuide.entries[c.ID]
			s.virtualGuide.mu.RUnlock()
			if entry == nil {
				continue
			}
			start, end = maxTime(start, entry.from), minTime(end, entry.until)
		}
		if !end.After(start) {
			continue
		}
		for _, p := range s.viewerGuide(ctx, s.personalChannel(ctx, c, viewer), start, end) {
			if matches(p.ID) {
				if err := consider(c, p); err != nil {
					return Programme{}, err
				}
			}
		}
	}
	for _, c := range virtual {
		if found.ID != "" {
			break
		}
		s.virtualGuide.mu.RLock()
		entry := s.virtualGuide.entries[c.ID]
		s.virtualGuide.mu.RUnlock()
		if c.Personal != nil || entry == nil || entry.playbackChannel.lengths == nil {
			continue
		}
		if p, ok := movedAiring(entry, maxTime(from, entry.from), minTime(until, entry.until), s.o.Now(), func(was Programme) bool { return matches(was.ID) }); ok {
			if err := consider(c, p); err != nil {
				return Programme{}, err
			}
		}
	}
	if found.ID == "" {
		return Programme{}, core.ErrNotFound
	}
	return found, nil
}

func (s *Service) matchImportedProgrammes(ctx context.Context, channels map[guideKey][]Channel, from, until time.Time, matches func(string) bool, consider func(Channel, Programme) error) error {
	keys := make([][2]string, 0, len(channels))
	for k := range channels {
		keys = append(keys, [2]string{k.source, k.guide})
	}
	keySet, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	form, err := s.guideForm(ctx)
	if err != nil {
		return err
	}
	rows, err := s.o.DB.QueryContext(ctx, `WITH ch(source_id, channel_id) AS (`+guideKeySet(s.o.DB)+`)
		SELECT ch.source_id, ch.channel_id, p.start_ms FROM ch CROSS JOIN `+form.rows("ch.source_id", "ch.channel_id")+`
		AND `+form.endsAfter("?2")+` AND p.start_ms<?3`,
		string(keySet), from.UnixMilli(), until.UnixMilli())
	if err != nil {
		return err
	}
	type match struct {
		channel Channel
		key     guideKey
		start   int64
		id      string
	}
	var found []match
	defer rows.Close()
	for rows.Next() {
		var k guideKey
		var start int64
		if err := rows.Scan(&k.source, &k.guide, &start); err != nil {
			return err
		}
		for _, c := range channels[k] {
			id := fmt.Sprintf("%s-%d", c.ID, start)
			if matches(id) {
				found = append(found, match{c, k, start, id})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, m := range found {
		var p Programme
		var raw []byte
		err := s.o.DB.QueryRowContext(ctx, `SELECT `+form.data()+` FROM `+form.rows("?1", "?2")+`
			AND p.start_ms=?3 AND p.end_ms>?4`,
			m.key.source, m.key.guide, m.start, from.UnixMilli()).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue // The guide refreshed between the identity read and detail read.
		}
		if err != nil {
			return err
		}
		if err := decodeAiring(raw, &p); err != nil {
			return err
		}
		p.ID, p.ChannelID, p.guideArtworkSource = m.id, m.channel.ID, m.key.source
		if err := consider(m.channel, p); err != nil {
			return err
		}
	}
	return nil
}
