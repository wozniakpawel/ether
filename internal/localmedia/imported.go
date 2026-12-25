package localmedia

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/localmedia/identify"
)

// Imported matches are folder-level overrides carried over from the
// retired Local folders plugin: everything under one top folder of
// a root belongs to one title, the way the plugin's manual matches
// worked. They are applied as manual matches (so they stick to the
// file across moves) after each scan's own matching, and they stay
// in place so a file added to the folder later inherits the title.

// ImportedMatch is one folder-level override.
type ImportedMatch struct {
	RootID int64  `json:"rootId"`
	Dir    string `json:"dir"` // top folder (or file) name relative to the root
	TMDB   int64  `json:"tmdb"`
	Kind   string `json:"kind"` // "movie" or "episode"
}

// ImportMatch stores one folder-level override for a root.
func (s *Service) ImportMatch(ctx context.Context, m ImportedMatch) error {
	if m.RootID <= 0 || m.TMDB <= 0 || (m.Kind != "movie" && m.Kind != "episode") {
		return fmt.Errorf("%w: an imported match needs a root, a TMDB id and a kind", ErrInvalid)
	}
	dir, err := NormalizeRelPath(m.Dir)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO local_imported_matches(root_id, dir, tmdb, kind) VALUES(?,?,?,?)
		ON CONFLICT(root_id, dir) DO UPDATE SET tmdb=excluded.tmdb, kind=excluded.kind`,
		m.RootID, dir, m.TMDB, m.Kind)
	return err
}

// ImportedMatches lists a root's folder-level overrides.
func (s *Service) ImportedMatches(ctx context.Context, rootID int64) ([]ImportedMatch, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT root_id, dir, tmdb, kind FROM local_imported_matches WHERE root_id=? ORDER BY dir`, rootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ImportedMatch
	for rows.Next() {
		var m ImportedMatch
		if err := rows.Scan(&m.RootID, &m.Dir, &m.TMDB, &m.Kind); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ImportDone reports whether a named one-time import has run.
func (s *Service) ImportDone(ctx context.Context, name string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM local_import_state WHERE name=?`, name).Scan(&one)
	return err == nil && one == 1, nil
}

// MarkImportDone records a one-time import as finished.
func (s *Service) MarkImportDone(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO local_import_state(name, done_at) VALUES(?,?) ON CONFLICT(name) DO NOTHING`,
		name, s.now().Unix())
	return err
}

// ApplyImportedMatches turns a root's folder-level overrides into
// manual matches on the files under each folder. It runs after a
// scan's own matching (so episode numbers the identifier read are
// reused), never overrides a match the owner already made by hand,
// and leaves a file whose season and episode cannot be read for
// Needs a look. It returns how many files it matched.
func (s *Service) ApplyImportedMatches(ctx context.Context, rootID int64) (int, error) {
	matches, err := s.ImportedMatches(ctx, rootID)
	if err != nil || len(matches) == 0 {
		return 0, err
	}
	applied := 0
	for _, m := range matches {
		prefix := m.Dir + "/"
		// Use SQL length(?) rather than Go's UTF-8 byte len(prefix):
		// both SQLite and PostgreSQL count Unicode characters in substr()
		// and length(), so non-ASCII folder names match accurately.
		rows, err := s.db.QueryContext(ctx, `SELECT id FROM local_files
			WHERE root_id=? AND manual=0 AND match_source NOT IN ('owner','manual') AND missing_since=0 AND kind IN (?,?,?)
			AND (relpath=? OR substr(relpath,1,length(?))=?) ORDER BY relpath`,
			rootID, int(KindVideo), int(KindDisc), int(KindStrm), m.Dir, prefix, prefix)
		if err != nil {
			return applied, err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return applied, err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return applied, err
		}
		_ = rows.Close()
		for _, id := range ids {
			done, err := s.applyImportedMatch(ctx, m, id)
			if err != nil {
				return applied, err
			}
			if done {
				applied++
			}
		}
	}
	return applied, nil
}

func (s *Service) applyImportedMatch(ctx context.Context, m ImportedMatch, fileID int64) (bool, error) {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return false, err
	}
	if f.Manual || f.MatchKind == "extra" || f.ExtraType != "" || f.MatchState == StateIgnored {
		return false, nil
	}
	cand := Candidate{TMDB: m.TMDB, Kind: m.Kind}
	manual := ManualMatch{Candidate: &cand, Kind: m.Kind, Season: -1}
	if m.Kind == "episode" {
		season, episodes, err := s.importedEpisodes(ctx, f)
		if err != nil {
			return false, err
		}
		if len(episodes) == 0 {
			return false, s.reviewImportedEpisode(ctx, f)
		}
		manual.Season, manual.Episodes = season, episodes
	}
	if err := s.resolveNeedsLook(ctx, fileID, manual, true); err != nil {
		return false, err
	}
	return true, nil
}

// importedEpisodes prefers existing coordinates from the identifier (including
// NFO and catalogue mappings) before parsing a filename for older review rows.
func (s *Service) importedEpisodes(ctx context.Context, f File) (int, []int, error) {
	if len(f.Episodes) > 0 {
		season := f.Episodes[0].Season
		episodes := make([]int, 0, len(f.Episodes))
		for _, e := range f.Episodes {
			if e.Season != season {
				return -1, nil, nil
			}
			episodes = append(episodes, e.Episode)
		}
		if validEpisodeMapping(season, episodes) {
			return season, episodes, nil
		}
	}
	parts, err := s.PartsOf(ctx, f.ID)
	if err != nil {
		return -1, nil, err
	}
	season, episodes, _ := identify.ParseEpisodeCoordinates(f.RelPath, f.Kind == KindDisc, len(parts) > 0)
	return season, episodes, nil
}

func (s *Service) reviewImportedEpisode(ctx context.Context, f File) error {
	if f.MatchState == StateNeedsLook || f.MatchSource == "arr" {
		return nil
	}
	root, err := s.GetRoot(ctx, f.RootID)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.fenceScan(ctx, tx, f.RootID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE local_files SET updated_at=updated_at WHERE id=?`, f.ID); err != nil {
		return err
	}
	current, found, err := s.getFileByIDTx(ctx, tx, f.ID)
	if err != nil || !found {
		return err
	}
	if current.Manual || current.MatchSource == "arr" || current.MatchState == StateNeedsLook ||
		current.MatchState == StateIgnored || current.MatchKind == "extra" || current.ExtraType != "" ||
		!current.MissingSince.IsZero() || current.RelPath != f.RelPath {
		return nil
	}
	if err := s.clearMatchTx(ctx, tx, current, root.LibraryID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='needs_look', match_kind='episode' WHERE id=?`, f.ID); err != nil {
		return err
	}
	if err := s.updateReviewCountTx(ctx, tx, current, true); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if current.TitleKey != 0 {
		s.notifyMembershipChanged(root.LibraryID)
	}
	return nil
}

func (s *Service) fullWalkName(rootID int64) string {
	name := "full-walk:" + strconv.FormatInt(rootID, 10)
	if s.nodeID != "" {
		name += ":" + s.nodeID
	}
	return name
}

// lastFullWalk is when this node last read a whole folder, or zero.
func (s *Service) lastFullWalk(ctx context.Context, rootID int64) (time.Time, error) {
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT done_at FROM local_import_state WHERE name=?`, s.fullWalkName(rootID)).Scan(&at)
	if err != nil {
		return time.Time{}, ignoreNoRows(err)
	}
	return time.Unix(at, 0), nil
}

func (s *Service) markFullWalk(ctx context.Context, rootID int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO local_import_state(name, done_at) VALUES(?,?)
		ON CONFLICT(name) DO UPDATE SET done_at=excluded.done_at`, s.fullWalkName(rootID), s.now().Unix())
	return err
}
