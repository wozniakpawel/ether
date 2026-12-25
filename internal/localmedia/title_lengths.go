package localmedia

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type titleFile struct {
	id       int64
	key      core.RatingKey
	measured bool
	length   time.Duration
}

// titleFiles are the whole files of films and single episodes among these titles.
// Files of several episodes, or in parts, say nothing about one title. With since
// it reads only films and series with a file that changed from then on.
func (s *Service) titleFiles(ctx context.Context, keys []core.RatingKey, since time.Time) ([]titleFile, error) {
	wanted, titles := make(map[core.RatingKey]bool, len(keys)), map[core.RatingKey]bool{}
	for _, key := range keys {
		title := key
		if key.Kind() == core.KindEpisode {
			title = core.ShowKey(key.TMDB())
		}
		if title.TMDB() != 0 {
			wanted[key], titles[title] = true, true
		}
	}
	var out []titleFile
	for chunk := range slices.Chunk(slices.Sorted(maps.Keys(titles)), 200) {
		if !since.IsZero() {
			var err error
			if chunk, err = s.changedTitles(ctx, chunk, since); err != nil {
				return nil, err
			} else if len(chunk) == 0 {
				continue
			}
		}
		args := []any{int(KindVideo)}
		for _, title := range chunk {
			args = append(args, int64(title))
		}
		rows, err := s.db.QueryContext(ctx, `SELECT f.id,f.title_key,f.match_kind,COALESCE(f.probe,''),f.probe_failed,COALESCE(MIN(e.season),-1),COALESCE(MIN(e.episode),-1),COUNT(e.file_id)
			FROM local_files f LEFT JOIN local_file_episodes e ON e.file_id=f.id
			WHERE f.kind=? AND f.title_key IN (`+strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")+`) AND f.title_key<>0
			AND f.match_state='matched' AND f.missing_since=0 AND f.unreadable=0
			AND NOT EXISTS (SELECT 1 FROM local_file_parts p WHERE p.file_id=f.id)
			GROUP BY f.id,f.title_key,f.match_kind,f.probe,f.probe_failed`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var f titleFile
			var title int64
			var kind, probe string
			var failed, season, episode, episodes int
			if err := rows.Scan(&f.id, &title, &kind, &probe, &failed, &season, &episode, &episodes); err != nil {
				_ = rows.Close()
				return nil, err
			}
			f.key = core.RatingKey(title)
			if kind == "episode" {
				if episodes != 1 || season < 0 || episode < 0 {
					continue
				}
				f.key = core.EpisodeKey(f.key.TMDB(), season, episode)
			}
			if !wanted[f.key] || failed != 0 {
				continue
			}
			if facts, ok := ParseProbe(probe); ok {
				if facts.Info.Estimated || facts.Info.DurationEstimated || facts.Info.Duration <= 0 {
					continue
				}
				f.measured, f.length = true, facts.Info.Duration
			}
			out = append(out, f)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Service) changedTitles(ctx context.Context, titles []core.RatingKey, since time.Time) ([]core.RatingKey, error) {
	args := []any{since.Unix()}
	for _, title := range titles {
		args = append(args, int64(title))
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT title_key FROM local_files
		WHERE updated_at>=? AND title_key IN (`+strings.TrimSuffix(strings.Repeat("?,", len(titles)), ",")+`) AND title_key<>0 AND match_state='matched'`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var changed []core.RatingKey
	for rows.Next() {
		var title int64
		if err := rows.Scan(&title); err != nil {
			return nil, err
		}
		changed = append(changed, core.RatingKey(title))
	}
	return changed, rows.Err()
}

// TitleLengths is how long the files of these titles run, as the last scan found
// it, and the titles that have only files which were never read. It reads none.
// With since it leaves out films and series whose files are all as they were then.
func (s *Service) TitleLengths(ctx context.Context, keys []core.RatingKey, since time.Time) (map[core.RatingKey][]time.Duration, []core.RatingKey, error) {
	files, err := s.titleFiles(ctx, keys, since)
	if err != nil {
		return nil, nil, err
	}
	lengths, unread := map[core.RatingKey][]time.Duration{}, map[core.RatingKey]bool{}
	for _, f := range files {
		if f.measured {
			lengths[f.key] = append(lengths[f.key], f.length)
		} else {
			unread[f.key] = true
		}
	}
	var missing []core.RatingKey
	for _, key := range keys {
		if unread[key] && len(lengths[key]) == 0 {
			missing = append(missing, key)
		}
	}
	return lengths, missing, nil
}

// MeasureTitle reads the headers of a title's files that were never read.
func (r *Runner) MeasureTitle(ctx context.Context, key core.RatingKey) ([]time.Duration, error) {
	files, err := r.svc.titleFiles(ctx, []core.RatingKey{key}, time.Time{})
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if !f.measured {
			if err := r.ensureProbed(ctx, f.id, true); err != nil {
				return nil, err
			}
		}
	}
	lengths, _, err := r.svc.TitleLengths(ctx, []core.RatingKey{key}, time.Time{})
	return lengths[key], err
}
