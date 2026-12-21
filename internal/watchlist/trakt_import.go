package watchlist

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
)

// traktWait is a change waiting for the viewer's Trakt watchlist.
type traktWait struct {
	revision string
	title    string
	add      bool
}

// traktKnown is what Ether knew about a viewer's Trakt watchlist before it
// read the list: the changes waiting to be sent and the titles on it.
type traktKnown struct {
	waiting map[core.RatingKey]traktWait
	listed  map[core.RatingKey]bool
}

func (s *Service) knownOnTrakt(ctx context.Context, uid int64) (*traktKnown, error) {
	known := &traktKnown{waiting: make(map[core.RatingKey]traktWait), listed: make(map[core.RatingKey]bool)}
	rows, err := s.db.QueryContext(ctx, `SELECT item_key,revision,title,add_title FROM watchlist_trakt_writes WHERE user_id=?`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var w traktWait
		if err := rows.Scan(&key, &w.revision, &w.title, &w.add); err != nil {
			return nil, err
		}
		known.waiting[key] = w
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	listed, err := s.db.QueryContext(ctx, `SELECT item_key FROM watchlist_items WHERE user_id=? AND source='trakt'`, uid)
	if err != nil {
		return nil, err
	}
	defer listed.Close()
	for listed.Next() {
		var key core.RatingKey
		if err := listed.Scan(&key); err != nil {
			return nil, err
		}
		known.listed[key] = true
	}
	return known, listed.Err()
}

// settleTraktImport squares a Trakt import with the viewer's waiting changes,
// in the transaction that accepted the import. A complete import drops the
// waiting changes it has settled: an add of a title already there and a
// removal of a title no longer there. Only changes that waited unchanged since
// before the list was read are dropped, and none that is being sent. It
// returns the import without the titles whose removal still waits, and with
// those Trakt accepted after the list was read.
func (s *Service) settleTraktImport(ctx context.Context, tx *sql.Tx, uid int64, known *traktKnown, snapshot core.WatchlistSnapshot) (core.WatchlistSnapshot, error) {
	listed := make(map[core.RatingKey]bool, len(snapshot.Titles))
	for _, title := range snapshot.Titles {
		listed[title.Key] = true
	}
	if snapshot.Complete {
		for key, w := range known.waiting {
			if w.add != listed[key] || (!w.add && mayBeListed(w.title, snapshot.Unidentified)) {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_trakt_writes WHERE user_id=? AND item_key=? AND revision=? AND lease_until<=?`,
				uid, key, w.revision, s.o.Now().Unix()); err != nil {
				return snapshot, err
			}
		}
	}
	removals, err := pendingTraktRemovals(ctx, tx, uid)
	if err != nil {
		return snapshot, err
	}
	titles := make([]core.Title, 0, len(snapshot.Titles))
	for _, title := range snapshot.Titles {
		if !removals[title.Key] {
			titles = append(titles, title)
		}
	}
	if snapshot.Complete {
		accepted, err := acceptedOnTrakt(ctx, tx, uid)
		if err != nil {
			return snapshot, err
		}
		for _, title := range accepted {
			if !known.listed[title.Key] && !listed[title.Key] {
				titles = append(titles, title)
			}
		}
	}
	snapshot.Titles = titles
	return snapshot, nil
}

// mayBeListed reports whether an entry Trakt gave without a TMDB ID can be the
// waiting title: same type, and no ID both have that differs.
func mayBeListed(raw string, unidentified []core.Title) bool {
	if len(unidentified) == 0 {
		return false
	}
	var title core.Title
	if err := json.Unmarshal([]byte(raw), &title); err != nil {
		return true
	}
	for _, entry := range unidentified {
		if entry.Type != title.Type ||
			(entry.IDs.IMDB != "" && title.IDs.IMDB != "" && entry.IDs.IMDB != title.IDs.IMDB) ||
			(entry.IDs.TVDB != 0 && title.IDs.TVDB != 0 && entry.IDs.TVDB != title.IDs.TVDB) {
			continue
		}
		return true
	}
	return false
}

// acceptedOnTrakt lists the titles recordOnTrakt recorded that no import has
// listed yet.
func acceptedOnTrakt(ctx context.Context, tx *sql.Tx, uid int64) ([]core.Title, error) {
	rows, err := tx.QueryContext(ctx, `SELECT item_key,title FROM watchlist_items WHERE user_id=? AND source='trakt' AND source_ordinal IS NULL`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var titles []core.Title
	for rows.Next() {
		var key core.RatingKey
		var raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		var title core.Title
		if json.Unmarshal([]byte(raw), &title) == nil {
			title.Key = key
			titles = append(titles, title)
		}
	}
	return titles, rows.Err()
}

func pendingTraktRemovals(ctx context.Context, tx *sql.Tx, uid int64) (map[core.RatingKey]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT item_key FROM watchlist_trakt_writes WHERE user_id=? AND add_title=0`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make(map[core.RatingKey]bool)
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys[key] = true
	}
	return keys, rows.Err()
}
