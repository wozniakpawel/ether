package localmedia

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
	"github.com/braedonsaunders/ether/internal/store"
)

const fileCols = `id, root_id, relpath, disk_relpath, dir, size, mtime, key_volume, key_index, kind,
	probe, match_state, match_source, confidence, match_kind, title_key, tmdb, imdb, tvdb, anidb,
	season, edition, version_group, extra_type, extra_of, missing_since, strikes, manual, unreadable, probe_failed, content_sample,
	COALESCE(identity_mtime,mtime) AS identity_mtime, COALESCE(identity_volume,key_volume) AS identity_volume,
	COALESCE(identity_index,key_index) AS identity_index, arr_file_key, arr_revision`

func scanFile(row interface{ Scan(...any) error }, extra ...any) (File, error) {
	var f File
	var probe sql.NullString
	var kind, manual, unreadable, probeFailed int
	var mt, missing, titleKey int64
	var kv, ki uint64
	// key_volume/key_index are stored as signed bit patterns of the uint64 key.
	var kvs, kis, identityMT, identityVolume, identityIndex int64
	err := row.Scan(append([]any{&f.ID, &f.RootID, &f.RelPath, &f.DiskRelPath, &f.Dir, &f.Size, &mt, &kvs, &kis, &kind,
		&probe, &f.MatchState, &f.MatchSource, &f.Confidence, &f.MatchKind, &titleKey, &f.TMDB,
		&f.IMDB, &f.TVDB, &f.AniDB, &f.Season, &f.Edition, &f.VersionGroup, &f.ExtraType, &f.ExtraOf,
		&missing, &f.Strikes, &manual, &unreadable, &probeFailed, &f.contentSample, &identityMT, &identityVolume, &identityIndex,
		&f.indexed.IndexKey, &f.indexed.IndexRevision}, extra...)...)
	if err != nil {
		return File{}, err
	}
	kv, ki = uint64(kvs), uint64(kis) //nolint:gosec // deliberate bit-pattern round trip
	f.Key = FileKey{Volume: kv, Index: ki}
	f.Kind = Kind(kind)
	f.Probe = probe.String
	f.TitleKey = core.RatingKey(titleKey)
	f.ModTime = nanoOrZero(mt)
	f.MissingSince = unixOrZero(missing)
	f.Manual, f.Unreadable = ownerMatch(manual, f.MatchSource), unreadable != 0
	f.probeFailed = probeFailed != 0
	f.identityVersion = (File{Size: f.Size, ModTime: nanoOrZero(identityMT), Key: FileKey{Volume: uint64(identityVolume), Index: uint64(identityIndex)}}).Version()
	return f, nil
}

func ownerMatch(manual int, source string) bool {
	return manual != 0 || source == "manual" || source == "owner"
}

func (s *Service) getFileByIDTx(ctx context.Context, tx *sql.Tx, id int64) (File, bool, error) {
	q := `SELECT ` + fileCols + ` FROM local_files WHERE id=?`
	if store.DialectOf(s.db) == store.Postgres {
		q += ` FOR UPDATE`
	}
	f, err := scanFile(tx.QueryRowContext(ctx, q, id))
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, false, nil
	}
	return f, err == nil, err
}

func (s *Service) getFileByPathTx(ctx context.Context, tx *sql.Tx, rootID int64, rel string) (File, bool, error) {
	q := `SELECT ` + fileCols + ` FROM local_files WHERE root_id=? AND relpath=?`
	if store.DialectOf(s.db) == store.Postgres {
		q += ` FOR UPDATE`
	}
	f, err := scanFile(tx.QueryRowContext(ctx, q, rootID, rel))
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, false, nil
	}
	return f, err == nil, err
}

// getStruckFileByKeyTx recovers a move only when exactly one recorded path
// with this FileKey is struck. Active hardlinks keep their own rows.
func (s *Service) getStruckFileByKeyTx(ctx context.Context, tx *sql.Tx, rootID int64, e Entry) (File, bool, error) {
	k := e.Key
	if k.IsZero() {
		return File{}, false, nil
	}
	f, err := scanFile(tx.QueryRowContext(ctx, `SELECT `+fileCols+` FROM local_files
		WHERE root_id=? AND key_volume=? AND key_index=? AND missing_since>0
		AND (content_sample='' OR ?='' OR (kind=? AND size=? AND content_sample=?))
		AND NOT EXISTS (SELECT 1 FROM local_files same WHERE same.root_id=local_files.root_id
			AND same.key_volume=local_files.key_volume AND same.key_index=local_files.key_index
			AND same.missing_since>0 AND same.id<>local_files.id) LIMIT 1`,
		rootID, int64(k.Volume), int64(k.Index), e.contentSample, e.Kind, e.Size, e.contentSample)) //nolint:gosec // bit-pattern round trip
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, false, nil
	}
	return f, err == nil, err
}

// GetFile reads one file row (with its episode refs).
func (s *Service) GetFile(ctx context.Context, id int64) (File, error) {
	f, err := scanFile(s.db.QueryRowContext(ctx, `SELECT `+fileCols+` FROM local_files WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, ErrNotFound
	}
	if err != nil {
		return File{}, err
	}
	eps, err := s.fileEpisodes(ctx, id)
	if err != nil {
		return File{}, err
	}
	f.Episodes = eps
	return f, nil
}

func (s *Service) fileEpisodes(ctx context.Context, id int64) ([]EpisodeRef, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT season, episode, absolute FROM local_file_episodes WHERE file_id=? ORDER BY season, episode`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []EpisodeRef
	for rows.Next() {
		var e EpisodeRef
		if err := rows.Scan(&e.Season, &e.Episode, &e.Absolute); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListFilesInDir lists a root directory's files (scanner reconciliation).
func (s *Service) ListFilesInDir(ctx context.Context, rootID int64, dir string) ([]File, error) {
	normDir, err := normalizeDirPrefix(dir)
	if err != nil {
		return nil, err
	}
	// No ORDER BY in SQL, sorted below instead: on a fresh database
	// (no planner statistics yet, exactly when a first scan runs)
	// SQLite satisfied ORDER BY relpath by walking the unique
	// (root_id, relpath) index over every file in the root and
	// filtering by dir, instead of seeking (root_id, dir). That
	// made each per-directory read cost the whole root. The seek
	// index is local_files_root_dir_rel.
	rows, err := s.db.QueryContext(ctx, `SELECT `+fileCols+` FROM local_files WHERE root_id=? AND dir=?`, rootID, normDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RelPath < out[j].RelPath })
	return out, nil
}

// Older scans could publish an episode without any playable coordinates.
const missingEpisodeCoordinates = `match_state='matched' AND match_kind='episode'
	AND NOT EXISTS (SELECT 1 FROM local_file_episodes e WHERE e.file_id=local_files.id AND e.season>=0 AND e.episode>=0)`

const identifyEligible = ` FROM local_files
		WHERE root_id=? AND missing_since=0 AND unreadable=0 AND kind IN (?,?,?)`

func (s *Service) selectIdentifyDirs(ctx context.Context, rootID int64, refreshLegacy bool, selectDir func(string) error) error {
	args := []any{rootID, int(KindVideo), int(KindDisc), int(KindStrm)}
	rows, err := s.db.QueryContext(ctx, "SELECT DISTINCT dir"+identifyEligible+` AND match_state<>'ignored'
			AND ((?=1 AND match_evidence='') OR (manual=0 AND match_source NOT IN ('arr','owner','manual')
			AND (match_state='unmatched' OR (match_state='needs_look' AND match_evidence NOT LIKE 'review:%')
			OR (match_state='matched' AND match_source='nfo' AND title_key=0)
			OR (`+missingEpisodeCoordinates+`) OR match_evidence LIKE 'moved:%' OR match_evidence LIKE 'retry:%')))`, append(args, b2i(refreshLegacy))...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var dir string
		if err := rows.Scan(&dir); err != nil {
			_ = rows.Close()
			return err
		}
		if err := selectDir(dir); err != nil {
			_ = rows.Close()
			return err
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if err := s.selectSplitStackDirs(ctx, rootID, selectDir); err != nil {
		return err
	}
	return nil
}

// dirsNeedingIdentify finds files that need another pass even if the scanner
// skipped their directory because its contents have not changed.
func (s *Service) dirsNeedingIdentify(ctx context.Context, rootID int64, arr map[string]identify.ArrInfo, selected map[string]bool, full, refreshLegacy bool, subtree string) error {
	args := []any{rootID, int(KindVideo), int(KindDisc), int(KindStrm)}
	if full {
		if err := s.selectIdentifyDirs(ctx, rootID, refreshLegacy, func(dir string) error {
			selected[dir] = true
			return nil
		}); err != nil {
			return err
		}
	}

	// Check saved assignments by path in bounded batches even when the
	// filesystem scan skipped an unchanged directory.
	const batch = 256
	values := make([]any, 0, batch)
	flush := func() error {
		if len(values) == 0 {
			return nil
		}
		query := "SELECT relpath,dir,match_state,match_source,title_key,arr_evidence" + identifyEligible +
			` AND manual=0 AND match_source NOT IN ('owner','manual') AND relpath IN (` + strings.TrimSuffix(strings.Repeat("?,", len(values)), ",") + ")"
		rows, err := s.db.QueryContext(ctx, query, append(args, values...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		values = values[:0]
		for rows.Next() {
			var rel, dir, state, source, evidence string
			var key core.RatingKey
			if err := rows.Scan(&rel, &dir, &state, &source, &key, &evidence); err != nil {
				return err
			}
			// An ignored part can carry the assignment for its stack.
			if state == StateIgnored || needsIdentify(rel, state, source, key, evidence, arr) {
				selected[dir] = true
			}
		}
		return rows.Err()
	}
	for rel := range arr {
		dir := dirOf(rel)
		if selected[dir] || (subtree != "" && dir != subtree && !strings.HasPrefix(dir, subtree+"/")) {
			continue
		}
		values = append(values, rel)
		if len(values) == batch {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

func needsIdentify(rel, state, source string, key core.RatingKey, evidence string, arr map[string]identify.ArrInfo) bool {
	info, mapped := arr[rel]
	if source == "arr" && (state == StateMatched || state == StateNeedsLook) {
		return mapped && evidence != info.Evidence()
	}
	switch state {
	case StateUnmatched, StateNeedsLook:
		return true
	case StateMatched:
		return mapped || (source == "nfo" && key == 0)
	case StatePersonal:
		return mapped
	default:
		return false
	}
}

// Only carry the facts identification and runtime review need across the
// matching window.
type identifyFile struct {
	id, size, mtime                               int64
	relPath                                       string
	kind                                          Kind
	state, source, arrEvidence, matchEvidence     string
	key                                           core.RatingKey
	manual, secondary, storedStack, missingCoords bool
}

func (s *Service) filesNeedingIdentify(ctx context.Context, rootID int64, dir string) ([]identifyFile, error) {
	normDir, err := normalizeDirPrefix(dir)
	if err != nil {
		return nil, err
	}
	// As in ListFilesInDir, sort after the directory seek. An SQL sort
	// can make SQLite walk the whole root before it has statistics.
	rows, err := s.db.QueryContext(ctx, `SELECT id,relpath,size,mtime,kind,match_state,match_source,title_key,arr_evidence,match_evidence,manual,
        EXISTS (SELECT 1 FROM local_file_parts p WHERE p.file_id=local_files.id AND p.ord>0),
        (`+missingEpisodeCoordinates+`)
		FROM local_files WHERE root_id=? AND dir=? AND missing_since=0 AND unreadable=0`, rootID, normDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var files []identifyFile
	for rows.Next() {
		var f identifyFile
		var manual int
		if err := rows.Scan(&f.id, &f.relPath, &f.size, &f.mtime, &f.kind, &f.state, &f.source, &f.key, &f.arrEvidence, &f.matchEvidence, &manual, &f.storedStack, &f.missingCoords); err != nil {
			return nil, err
		}
		// Secondary parts must be visible to the identifier on retry.
		f.manual = ownerMatch(manual, f.source)
		_, _, numbered := identify.StackPart(f.relPath)
		f.secondary = f.state == StateIgnored && (numbered || f.storedStack) &&
			(f.kind == KindVideo || f.kind == KindStrm)
		files = append(files, f)
	}
	slices.SortFunc(files, func(a, b identifyFile) int { return strings.Compare(a.relPath, b.relPath) })
	return files, rows.Err()
}

// clearMatchTx resets a file to unmatched, dropping candidates and personal
// rows, and fixing catalogue membership.
func (s *Service) clearMatchTx(ctx context.Context, tx *sql.Tx, f File, libraryID core.LibraryID) error {
	if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='unmatched', match_source='', arr_evidence='', match_evidence='',
		confidence=0, match_kind='', title_key=0, tmdb=0, imdb='', tvdb=0, anidb=0, season=-1,
		edition='', version_group='', extra_type='', extra_of='', manual=0, updated_at=?
		WHERE id=?`, s.now().Unix(), f.ID); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM local_candidates WHERE file_id=?`,
		`DELETE FROM local_file_episodes WHERE file_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, q, f.ID); err != nil {
			return err
		}
	}
	if err := s.deletePersonalTx(ctx, tx, libraryID, f.ID); err != nil {
		return err
	}
	if f.TitleKey != 0 {
		return s.dropMembershipIfLastTx(ctx, tx, libraryID, f.TitleKey, f.ID)
	}
	return nil
}

func (s *Service) addMembershipTx(ctx context.Context, tx *sql.Tx, libraryID core.LibraryID, key core.RatingKey) error {
	if key == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id, key) VALUES(?,?) ON CONFLICT DO NOTHING`,
		core.CatalogueSourceStorageKey(core.LocalCatalogueSource(libraryID)), int64(key))
	return err
}

func (s *Service) dropMembershipIfLastTx(ctx context.Context, tx *sql.Tx, libraryID core.LibraryID, key core.RatingKey, exceptFile int64) error {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM local_files f JOIN local_roots r ON r.id=f.root_id
		WHERE r.library_id=? AND f.title_key=? AND f.match_state='matched' AND f.id<>?`,
		int64(libraryID), int64(key), exceptFile).Scan(&n)
	if err != nil || n > 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM libraries_catalogue_members WHERE source_id=? AND key=?`,
		core.CatalogueSourceStorageKey(core.LocalCatalogueSource(libraryID)), int64(key))
	return err
}

func (s *Service) deleteFileTx(ctx context.Context, tx *sql.Tx, f File, libraryID core.LibraryID) error {
	if err := s.deletePersonalTx(ctx, tx, libraryID, f.ID); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM local_candidates WHERE file_id=?`,
		`DELETE FROM local_sidecars WHERE file_id=?`,
		`DELETE FROM local_sidecar_ids WHERE file_id=?`,
		`DELETE FROM local_file_parts WHERE file_id=?`,
		`DELETE FROM local_file_episodes WHERE file_id=?`,
		`DELETE FROM local_files WHERE id=?`,
	} {
		if _, err := tx.ExecContext(ctx, q, f.ID); err != nil {
			return err
		}
	}
	if f.TitleKey != 0 {
		return s.dropMembershipIfLastTx(ctx, tx, libraryID, f.TitleKey, f.ID)
	}
	return nil
}

// ApplyChanges applies scanner changes for one root in small transactions.
//
// Offline rules (spec item 5):
//   - an offline root changes nothing but its state: every change is ignored;
//   - OpMissing adds one strike and sets missing_since. The scanner emits
//     it once, so the row is NOT removed here; ConfirmMissing removes it
//     after a later online scan completes without it reappearing;
//   - struck rows are not returned by ScanStateFiles, and a reappearing
//     file (Added at the same path, or the same FileKey elsewhere) clears
//     the strike;
//   - OpMoved keeps the row (and its manual match) and updates the path.
//
// Replacement rule: when a file reappears at the identical relpath with a
// different non-zero key, owner decisions and personal metadata stay on the
// row. Automatic title matches can be cleared for a different recording.
func (s *Service) ApplyChanges(ctx context.Context, rootID int64, changes []Change) error {
	if len(changes) == 0 {
		return nil
	}
	root, err := s.GetRoot(ctx, rootID)
	if err != nil {
		return err
	}
	if !root.Online {
		return nil
	}
	aborted := false
	membershipTouched := false
	for lo := 0; lo < len(changes) && !aborted; {
		hi := min(lo+s.batch, len(changes))
		hi = extendBatchForMoveChains(changes, lo, hi)
		touched, err := s.applyChangeBatch(ctx, root, changes[lo:hi], &aborted)
		if touched {
			membershipTouched = true
		}
		if err != nil {
			if membershipTouched {
				s.notifyMembershipChanged(root.LibraryID)
			}
			return err
		}
		lo = hi
		if lo < len(changes) && !aborted {
			if err := s.yield(ctx); err != nil {
				if membershipTouched {
					s.notifyMembershipChanged(root.LibraryID)
				}
				return err
			}
		}
	}
	if membershipTouched {
		s.notifyMembershipChanged(root.LibraryID)
	}
	if aborted {
		return nil
	}
	return s.refreshCountsMaybe(ctx, rootID, len(changes))
}

// extendBatchForMoveChains keeps coupled OpMoved swaps/chains (e.g. a->b, b->a)
// in one transaction if they would otherwise straddle a batch boundary.
func extendBatchForMoveChains(changes []Change, lo, hi int) int {
	for hi < len(changes) {
		dests := map[string]bool{}
		for _, ch := range changes[lo:hi] {
			if ch.Op == OpMoved {
				if rel, err := NormalizeRelPath(ch.Entry.RelPath); err == nil {
					dests[rel] = true
				}
			}
		}
		if len(dests) == 0 {
			return hi
		}
		extended := hi
		for i := hi; i < len(changes); i++ {
			if changes[i].Op != OpMoved || changes[i].FromRelPath == "" {
				continue
			}
			if from, err := NormalizeRelPath(changes[i].FromRelPath); err == nil && dests[from] {
				extended = i + 1
			}
		}
		if extended == hi {
			return hi
		}
		hi = extended
	}
	return hi
}

func (s *Service) applyChangeBatch(ctx context.Context, root Root, batch []Change, aborted *bool) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.fenceScan(ctx, tx, root.ID); err != nil {
		return false, err
	}
	// Re-check online INSIDE the transaction: a root that drops mid-scan stops here.
	var online int
	if err := tx.QueryRowContext(ctx, `SELECT `+RootOnlineSQL+` FROM local_roots r`+RootNodeJoinSQL+` WHERE r.id=? AND r.path=?`, s.nodeID, root.ID, root.Path).Scan(&online); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			*aborted = true
			return false, nil
		}
		return false, err
	}
	if online == 0 {
		*aborted = true
		return false, nil
	}

	var personal personalSearchBatch
	if store.DialectOf(s.db) == store.Postgres {
		ctx, personal, err = startPersonalPostgresBatch(ctx, tx)
		if err != nil {
			return false, err
		}
	}
	laterMoveFrom := map[string]int{}
	for _, ch := range batch {
		if ch.Op == OpMoved && ch.FromRelPath != "" {
			if from, err := NormalizeRelPath(ch.FromRelPath); err == nil {
				laterMoveFrom[from]++
			}
		}
	}
	parked := map[string]int64{}
	touched := false

	for _, ch := range batch {
		if err := s.applyChangeTx(ctx, tx, root, ch, laterMoveFrom, parked, &touched); err != nil {
			return false, err
		}
	}
	// A displaced recording can show up elsewhere in a later batch or scan.
	for _, id := range parked {
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET missing_since=CASE WHEN missing_since=0 THEN ? ELSE missing_since END,
			strikes=1 WHERE id=?`, s.now().Unix(), id); err != nil {
			return false, err
		}
	}
	if personal != nil {
		if err := personal.finishPostgres(ctx, tx); err != nil {
			return false, err
		}
	}
	paths := make([]string, 0, 2*len(batch))
	for _, change := range batch {
		for _, raw := range []string{change.Entry.RelPath, change.FromRelPath} {
			if rel, err := NormalizeRelPath(raw); err == nil {
				paths = append(paths, rel)
			}
		}
	}
	if err := s.publishLocalPartsAtPaths(ctx, tx, root.ID, paths); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return touched, nil
}

func resolveDiskRelPath(rel, rawDisk string) (string, error) {
	if rawDisk == "" {
		return rel, nil
	}
	return validateDiskRelPath(rawDisk)
}

func (s *Service) applyChangeTx(ctx context.Context, tx *sql.Tx, root Root, ch Change, laterMoveFrom map[string]int, parked map[string]int64, touched *bool) error {
	rel, err := NormalizeRelPath(ch.Entry.RelPath)
	if err != nil {
		return err
	}
	now := s.now().Unix()
	e := ch.Entry
	switch ch.Op {
	case OpMissing:
		f, ok, err := s.getFileByPathTx(ctx, tx, root.ID, rel)
		if err != nil || !ok {
			return err
		}
		// Idempotent: replaying OpMissing on an already-struck row is a no-op.
		if !f.MissingSince.IsZero() && f.Strikes > 0 || !e.ModTime.IsZero() && (e.Size != f.Size || !e.ModTime.Equal(f.ModTime) ||
			scannedComparisonKey(f.Key, e).ReplacedBy(scan.FileKey(e.Key))) {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE local_files SET strikes=strikes+1, missing_since=?, updated_at=? WHERE id=?`,
			now, now, f.ID)
		return err
	case OpMoved:
		diskRel, err := resolveDiskRelPath(rel, e.DiskRelPath)
		if err != nil {
			return err
		}
		from := rel
		if ch.FromRelPath != "" {
			r, err := NormalizeRelPath(ch.FromRelPath)
			if strings.HasPrefix(ch.FromRelPath, "/parked/") {
				r, err = ch.FromRelPath, nil
			}
			if err != nil {
				return err
			}
			from = r
			if laterMoveFrom[from] > 0 {
				laterMoveFrom[from]--
			}
		}
		var f File
		var ok bool
		if parkedID, wasParked := parked[from]; wasParked {
			delete(parked, from)
			f, ok, err = s.getFileByIDTx(ctx, tx, parkedID)
			if err != nil {
				return err
			}
		}
		if !ok {
			f, ok, err = s.getFileByPathTx(ctx, tx, root.ID, from)
			if err != nil {
				return err
			}
		}
		if !ok {
			// Check if the move already landed at rel (idempotent replay) before
			// falling back to struck-key matching.
			if already, aok, err := s.getFileByPathTx(ctx, tx, root.ID, rel); err != nil {
				return err
			} else if aok && !scannedComparisonKey(already.Key, e).ReplacedBy(scan.FileKey(e.Key)) {
				if e.verifiedRootVolume && scan.FileKey(already.Key).SameIndexOnDifferentVolume(scan.FileKey(e.Key)) {
					return s.updateScannedFileTx(ctx, tx, already, rel, diskRel, e)
				}
				_, err := tx.ExecContext(ctx, `UPDATE local_files SET disk_relpath=?, strikes=0, missing_since=0, updated_at=? WHERE id=?`,
					diskRel, now, already.ID)
				return err
			}
			f, ok, err = s.getStruckFileByKeyTx(ctx, tx, root.ID, e)
			if err != nil {
				return err
			}
			if !ok {
				return s.insertFileTx(ctx, tx, root.ID, rel, diskRel, e) // move from unknown = add
			}
		}
		// Keep the displaced identity recoverable even when a later observation
		// has yet to discover its new path. The synthetic path is outside the
		// normalized path namespace; disk_relpath retains the real location.
		if dest, dok, err := s.getFileByPathTx(ctx, tx, root.ID, rel); err != nil {
			return err
		} else if dok && dest.ID != f.ID {
			tmpPath := "/parked/" + strconv.FormatInt(dest.ID, 10)
			if _, err := tx.ExecContext(ctx, `UPDATE local_files SET relpath=?,
				disk_relpath=CASE WHEN disk_relpath='' THEN ? ELSE disk_relpath END,
				missing_since=CASE WHEN missing_since=0 THEN ? ELSE missing_since END, strikes=1 WHERE id=?`,
				tmpPath, dest.RelPath, now, dest.ID); err != nil {
				return err
			}
			if err := movePartReferences(ctx, tx, root.ID, dest.RelPath, tmpPath); err != nil {
				return err
			}
			if laterMoveFrom[rel] > 0 {
				parked[rel] = dest.ID
			}
		}
		if err := s.updateScannedFileTx(ctx, tx, f, rel, diskRel, e); err != nil {
			return err
		}
		if err := movePartReferences(ctx, tx, root.ID, f.RelPath, rel); err != nil {
			return err
		}
		if f.MatchState == StatePersonal {
			return s.upsertPersonalTx(ctx, tx, root.LibraryID, f.ID, timeNano(e.ModTime), personalChain(rel), personalTitle(rel))
		}
		return nil
	default: // Added, Modified
		diskRel, err := resolveDiskRelPath(rel, e.DiskRelPath)
		if err != nil {
			return err
		}
		if ch.volumeOnly {
			// Another node may have reconciled this path since the walk. A
			// volume refresh only writes to the file version we observed.
			volume, index := int64(e.Key.Volume), int64(e.Key.Index) //nolint:gosec // bit-pattern round trip
			_, err := tx.ExecContext(ctx, `UPDATE local_files SET `+keepIdentityVersion+`key_volume=?
				WHERE root_id=? AND relpath=? AND disk_relpath=? AND size=? AND mtime=? AND kind=?
				AND key_index=? AND key_volume<>0 AND key_volume<>? AND missing_since=0`,
				volume, root.ID, rel, diskRel, e.Size, timeNano(e.ModTime), int(e.Kind), index, volume)
			return err
		}
		f, ok, err := s.getFileByPathTx(ctx, tx, root.ID, rel)
		if err != nil {
			return err
		}
		if !ok {
			// A struck row with the same FileKey is a reappearing move; active
			// rows with the same FileKey are hardlinks and stay separate.
			if moved, mok, err := s.getStruckFileByKeyTx(ctx, tx, root.ID, e); err != nil {
				return err
			} else if mok {
				return s.applyChangeTx(ctx, tx, root, Change{Op: OpMoved, Entry: e, FromRelPath: moved.RelPath}, laterMoveFrom, parked, touched)
			}
			return s.insertFileTx(ctx, tx, root.ID, rel, diskRel, e)
		}
		if err := s.updateScannedFileTx(ctx, tx, f, rel, diskRel, e); err != nil {
			return err
		}
		replaced := scannedComparisonKey(f.Key, e).ReplacedBy(scan.FileKey(e.Key))
		if replaced && !unchangedRecording(ctx, f, e) && !f.Manual && f.MatchState != StatePersonal {
			if f.MatchState != StateUnmatched {
				if f.TitleKey != 0 {
					*touched = true
				}
				// A different file now sits here; its match must be redone.
				return s.clearMatchTx(ctx, tx, f, root.LibraryID)
			}
		}
		if f.MatchState == StatePersonal && timeNano(e.ModTime) != timeNano(f.ModTime) {
			if _, err := tx.ExecContext(ctx, `UPDATE local_personal SET mtime=? WHERE file_id=?`, timeNano(e.ModTime), f.ID); err != nil {
				return err
			}
		}
		return nil
	}
}

func movePartReferences(ctx context.Context, tx *sql.Tx, rootID int64, from, to string) error {
	if from == to {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE local_file_parts SET relpath=? WHERE relpath=?
		AND file_id IN (SELECT id FROM local_files WHERE root_id=?)`, to, from, rootID)
	return err
}

// Reset the derived facts that describe a specific version of a file together.
const resetFileVersion = `identity_mtime=NULL, identity_volume=NULL, identity_index=NULL, runtime_reviewed=0, `

// Keep the initial release and poster revision when the recording is unchanged.
const keepIdentityVersion = `identity_mtime=COALESCE(identity_mtime,mtime),
	identity_volume=COALESCE(identity_volume,key_volume), identity_index=COALESCE(identity_index,key_index), `

// Compare a recorded key on the verified storage using the current volume.
// The write still stores the observed key and rechecks size and mtime.
func scannedComparisonKey(recorded FileKey, observed Entry) scan.FileKey {
	key := scan.FileKey(recorded)
	if observed.verifiedRootVolume && key.SameIndexOnDifferentVolume(scan.FileKey(observed.Key)) {
		key.Volume = observed.Key.Volume
	}
	return key
}

func unchangedRecording(ctx context.Context, f File, e Entry) bool {
	if f.Kind != e.Kind || f.Size != e.Size {
		return false
	}
	if f.indexed.IndexKey != "" && e.indexed.IndexKey != "" {
		return f.indexed.IndexKey == e.indexed.IndexKey && (f.RelPath != e.RelPath || f.ModTime.Equal(e.ModTime))
	}
	if f.contentSample != "" && e.contentSample != "" {
		return f.contentSample == e.contentSample
	}
	// Keep a same-path version with the recorded size and timestamp
	// after root validation when a content comparison is unavailable.
	return scanEpoch(ctx) != 0 && f.RelPath == e.RelPath && f.ModTime.Equal(e.ModTime)
}

func (s *Service) updateScannedFileTx(ctx context.Context, tx *sql.Tx, f File, rel, diskRel string, e Entry) error {
	before := f.Version()
	before.Key = scannedComparisonKey(f.Key, e)
	after := scan.FileVersion{Size: e.Size, ModTime: e.ModTime, Key: scan.FileKey(e.Key)}
	q := `UPDATE local_files SET `
	var args []any
	sameContent := unchangedRecording(ctx, f, e)
	reset := before.Changed(after) && !sameContent || f.indexed.IndexKey != "" && e.indexed.IndexKey != "" && f.indexed.IndexKey != e.indexed.IndexKey
	previousProbe, probed := ParseProbe(f.Probe)
	writeProbe := reset || !probed && e.arrProbe != "" || previousProbe.FromArr && e.ownFacts ||
		(previousProbe.Info.Estimated || previousProbe.FromArr) && (e.arrProbe != "" || e.indexed.IndexRevision == "") &&
			(f.Probe != e.arrProbe || f.indexed.IndexRevision != e.indexed.IndexRevision)
	if writeProbe {
		q += `probe=?, probe_failed=0, personal_runtime=?, video_resolution=?, `
		args = append(args, nullableProbe(e.arrProbe), int64(probeDuration(e.arrProbe)), probeResolution(e.arrProbe))
	}
	if reset {
		q += resetFileVersion
	} else {
		if sameContent || f.Key != e.Key {
			q += keepIdentityVersion
		}
		if !writeProbe && (f.RelPath != rel || !f.MissingSince.IsZero()) {
			// A move can make a formerly inaccessible file readable again.
			q += `probe_failed=0, `
		}
	}
	if f.RelPath != rel {
		q += `match_evidence=CASE WHEN match_evidence LIKE 'moved:%' OR match_evidence LIKE 'retry:moved:%' THEN match_evidence
			WHEN match_evidence LIKE 'retry:%' THEN 'retry:moved:' || substr(match_evidence,7) ELSE 'moved:' || match_evidence END, `
	}
	sample := e.contentSample
	if sample == "" && e.indexed.IndexRevision == "" && !before.Changed(after) && f.Kind == e.Kind {
		sample = f.contentSample
	}
	args = append(args, rel, diskRel, dirOf(rel), e.Size, timeNano(e.ModTime), int64(e.Key.Volume), int64(e.Key.Index), //nolint:gosec
		int(e.Kind), sample, b2i(e.Unreadable), e.indexed.IndexKey, e.indexed.IndexRevision, s.now().Unix(), f.ID)
	_, err := tx.ExecContext(ctx, q+`relpath=?, disk_relpath=?, dir=?, size=?, mtime=?,
		key_volume=?, key_index=?, kind=?, content_sample=?, unreadable=?, arr_file_key=?, arr_revision=?,
		strikes=0, missing_since=0, updated_at=? WHERE id=?`, args...)
	return err
}

func (s *Service) insertFileTx(ctx context.Context, tx *sql.Tx, rootID int64, rel, diskRel string, e Entry) error {
	id, err := nextSeq(ctx, tx, 2)
	if err != nil {
		return err
	}
	now := s.now().Unix()
	_, err = tx.ExecContext(ctx, `INSERT INTO local_files(id, root_id, relpath, disk_relpath, dir, size, mtime,
		key_volume, key_index, kind, content_sample, unreadable, arr_file_key, arr_revision, probe, personal_runtime, video_resolution, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(root_id, relpath) DO NOTHING`,
		id, rootID, rel, diskRel, dirOf(rel), e.Size, timeNano(e.ModTime), int64(e.Key.Volume), int64(e.Key.Index), //nolint:gosec
		int(e.Kind), e.contentSample, b2i(e.Unreadable), e.indexed.IndexKey, e.indexed.IndexRevision,
		nullableProbe(e.arrProbe), int64(probeDuration(e.arrProbe)), probeResolution(e.arrProbe), now, now)
	return err
}

func nullableProbe(raw string) any {
	if raw == "" {
		return nil
	}
	return raw
}

// titleKeyFor derives the catalogue rating key for a candidate, 0 when the
// candidate carries no TMDB id (wave 2 can backfill from ID lookups).
func titleKeyFor(c Candidate, kind string) core.RatingKey {
	if c.TMDB <= 0 {
		return 0
	}
	k := c.Kind
	if k == "" {
		k = kind
	}
	if k == "movie" {
		return core.MovieKey(c.TMDB)
	}
	return core.ShowKey(c.TMDB)
}

// ApplyProposals stores identifier results in small transactions.
//
// Two paths per file (owner rule): Source "arr" is authoritative — the file
// matches its first candidate with no confidence bar, never goes to Needs a
// look, and is never re-matched by a non-Arr proposal. Everything else
// matches only at or above MatchThreshold. A manual match is never
// overwritten by a proposal. Idempotent.
func (s *Service) ApplyProposals(ctx context.Context, rootID int64, props []Proposal) error {
	if len(props) == 0 {
		return nil
	}
	root, err := s.GetRoot(ctx, rootID)
	if err != nil {
		return err
	}
	membershipTouched := false
	err = s.inBatches(ctx, len(props), func(ctx context.Context, lo, hi int) error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := s.fenceScan(ctx, tx, rootID); err != nil {
			return err
		}
		dialect := store.DialectOf(s.db)
		var personal personalSearchBatch
		if dialect == store.Postgres {
			ctx, personal, err = startPersonalPostgresBatch(ctx, tx)
		} else {
			ctx, personal, err = startPersonalScanRankBatch(ctx, tx, dialect, props[lo:hi])
		}
		if err != nil {
			return err
		}
		batchTouched := false
		for _, p := range props[lo:hi] {
			if err := s.applyProposalTx(ctx, tx, root, p, &batchTouched); err != nil {
				return err
			}
		}
		if dialect == store.Postgres {
			err = personal.finishPostgres(ctx, tx)
		} else {
			err = personal.finishSQLite(ctx, tx)
		}
		if err != nil {
			return err
		}
		paths := make([]string, 0, hi-lo)
		for _, p := range props[lo:hi] {
			rel, _ := NormalizeRelPath(p.RelPath) // applyProposalTx validated it.
			paths = append(paths, rel)
		}
		if err := s.publishLocalPartsAtPaths(ctx, tx, root.ID, paths); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if batchTouched {
			membershipTouched = true
		}
		return nil
	})
	if membershipTouched {
		s.notifyMembershipChanged(root.LibraryID)
	}
	if err != nil {
		return err
	}
	return s.refreshCountsMaybe(ctx, rootID, len(props))
}

func (s *Service) applyProposalTx(ctx context.Context, tx *sql.Tx, root Root, p Proposal, touched *bool) error {
	rel, err := NormalizeRelPath(p.RelPath)
	if err != nil {
		return err
	}
	f := File{RelPath: rel}
	var mtime, size, missing int64
	var manual int
	var arrEvidence, matchEvidence string
	query := `SELECT id,mtime,size,missing_since,manual,match_state,match_source,title_key,tmdb,imdb,tvdb,anidb,arr_evidence,match_evidence,season
		FROM local_files WHERE root_id=? AND relpath=?`
	if store.DialectOf(s.db) == store.Postgres {
		query += ` FOR UPDATE`
	}
	err = tx.QueryRowContext(ctx, query, root.ID, rel).
		Scan(&f.ID, &mtime, &size, &missing, &manual, &f.MatchState, &f.MatchSource, &f.TitleKey,
			&f.TMDB, &f.IMDB, &f.TVDB, &f.AniDB, &arrEvidence, &matchEvidence, &f.Season)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // proposal for an unknown file: nothing to store yet
	}
	if err != nil {
		return err
	}
	if p.scannedID != 0 && (p.scannedID != f.ID || p.scannedMtime != mtime || p.scannedSize != size || missing != 0) {
		return nil
	}
	f.Manual = ownerMatch(manual, f.MatchSource)
	now := s.now().Unix()

	// Sidecars and parts are facts about the file, kept even for manuals.
	if err := s.replaceSidecarsTx(ctx, tx, f.ID, p.Sidecars); err != nil {
		return err
	}
	if !p.preserveParts {
		if err := s.replacePartsTx(ctx, tx, root, f, p.Parts, touched); err != nil {
			return err
		}
	}
	previous := strings.TrimPrefix(matchEvidence, "retry:")
	if f.Manual {
		if p.matchEvidence != "" && previous != p.matchEvidence {
			_, err := tx.ExecContext(ctx, `UPDATE local_files SET match_evidence=? WHERE id=?`, p.matchEvidence, f.ID)
			return err
		}
		return nil
	}
	// A weaker filename result after a move or NFO change must not wipe
	// an established title or reclassify a personal recording. Explicit
	// evidence (including Arr, tags and valid NFO edits) can still rematch.
	weak := p.Kind != "extra" && p.Source != "arr" && p.Source != "tag" && p.Source != "nfo"
	moved := strings.HasPrefix(previous, "moved:")
	inconclusive := len(p.Candidates) == 0 || p.NeedsLook || p.Confidence < MatchThreshold
	movedToDifferentTitle := moved && len(p.Candidates) > 0 && titleKeyFor(p.Candidates[0], p.Kind) != f.TitleKey
	if weak && ((f.MatchState == StateMatched && f.TitleKey != 0 && (inconclusive || movedToDifferentTitle)) ||
		(f.MatchState == StatePersonal && moved)) {
		p.companionsOnly = true
	}
	if p.companionsOnly {
		if p.retryMatch && previous == matchEvidence {
			_, err := tx.ExecContext(ctx, `UPDATE local_files SET match_evidence=? WHERE id=?`, "retry:"+previous, f.ID)
			return err
		}
		if previous, moved := strings.CutPrefix(previous, "moved:"); moved && !p.retryMatch {
			_, err := tx.ExecContext(ctx, `UPDATE local_files SET match_evidence=? WHERE id=?`, previous, f.ID)
			return err
		}
		return nil
	}
	arr := p.Source == "arr"
	if f.MatchSource == "arr" && (f.MatchState == StateMatched || f.MatchState == StateNeedsLook) {
		if !arr || (p.matchEvidence == "" && arrEvidence != "" && arrEvidence == p.arrEvidence) {
			return nil
		}
	}
	if arr && (len(p.Candidates) == 0 || p.Kind == "personal") {
		return nil
	}

	evidence := p.matchEvidence
	if strings.HasPrefix(previous, "moved:") && f.MatchState == StateMatched &&
		(f.MatchSource == "tag" || f.MatchSource == "nfo") && !arr && p.Kind != "extra" &&
		len(p.Candidates) > 0 && conflictsWithMatch(f, p.Candidates[0]) {
		p.NeedsLook = true
		evidence = "review:" + evidence
	}
	if evidence != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_evidence=? WHERE id=?`, evidence, f.ID); err != nil {
			return err
		}
	}

	// Candidates: top 3, stored whatever the outcome.
	if _, err := tx.ExecContext(ctx, `DELETE FROM local_candidates WHERE file_id=?`, f.ID); err != nil {
		return err
	}
	for i, c := range p.Candidates {
		if i >= 3 {
			break
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_candidates(file_id, rank, tmdb, imdb, tvdb, anidb, title, year, kind, score)
			VALUES(?,?,?,?,?,?,?,?,?,?)`, f.ID, i, c.TMDB, c.IMDB, c.TVDB, c.AniDB, c.Title, c.Year, c.Kind, c.Score); err != nil {
			return err
		}
	}

	previousKey := f.TitleKey
	matched := len(p.Candidates) > 0 && p.Kind != "personal" && !p.NeedsLook && (arr || p.Confidence >= MatchThreshold)
	switch {
	case p.Kind == "extra" && !arr:
		// An extra belongs to its title folder; it is never a match
		// of its own and never a queue item.
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='matched', match_source=?,
			confidence=?, match_kind='extra', title_key=0, tmdb=0, imdb='', tvdb=0, anidb=0, season=-1,
			version_group='', edition=?, extra_type=?, extra_of=?, updated_at=? WHERE id=?`,
			p.Source, p.Confidence, p.Edition, p.ExtraType, p.ExtraOf, now, f.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM local_file_episodes WHERE file_id=?`, f.ID); err != nil {
			return err
		}
		if err := s.deletePersonalTx(ctx, tx, root.LibraryID, f.ID); err != nil {
			return err
		}
	case p.Kind == "personal" && !arr:
		chain := p.PersonalPath
		if len(chain) == 0 {
			chain = personalChain(rel)
		}
		title := personalTitle(rel)
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='personal', match_source=?,
			confidence=?, match_kind='personal', title_key=0, tmdb=0, imdb='', tvdb=0, anidb=0, season=-1,
			edition='', version_group='', extra_type='', extra_of='', updated_at=? WHERE id=?`,
			p.Source, p.Confidence, now, f.ID); err != nil {
			return err
		}
		if err := s.upsertPersonalTx(ctx, tx, root.LibraryID, f.ID, mtime, chain, title); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM local_file_episodes WHERE file_id=?`, f.ID); err != nil {
			return err
		}
	case matched:
		c := p.Candidates[0]
		key := titleKeyFor(c, p.Kind)
		season := -1
		if p.Kind == "episode" || p.Kind == "extra" {
			season = p.Season
		}
		keepEpisodes := previousKey == key && f.MatchState == StateMatched && p.Kind == "episode" &&
			f.Season >= 0 && len(p.Episodes) == 0 && len(p.Coordinates) == 0
		if keepEpisodes {
			season = f.Season
		}
		conf := p.Confidence
		if arr {
			conf = 1
		}
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='matched', match_source=?, arr_evidence=?,
			confidence=?, catalogue_pending=CASE WHEN match_state='matched' AND tmdb=? AND match_kind=? AND season=?
				THEN catalogue_pending ELSE 1 END, match_kind=?, title_key=?, tmdb=?, imdb=?, tvdb=?, anidb=?, season=?,
			edition=CASE WHEN ?<>'' THEN ? WHEN ?=1 THEN edition ELSE '' END,
			version_group=?, extra_type=?, extra_of=?, runtime_reviewed=?, updated_at=? WHERE id=?`,
			p.Source, p.arrEvidence, conf, c.TMDB, p.Kind, season, p.Kind, int64(key), c.TMDB, c.IMDB, c.TVDB, c.AniDB, season,
			p.Edition, p.Edition, b2i(moved && previousKey == key && key != 0), p.VersionGroup, p.ExtraType, p.ExtraOf, b2i(p.runtimeReviewed), now, f.ID); err != nil {
			return err
		}
		if err := s.deletePersonalTx(ctx, tx, root.LibraryID, f.ID); err != nil {
			return err
		}
		epProp := Proposal{Season: p.Season}
		if p.Kind == "episode" || p.Kind == "extra" {
			epProp.Episodes = p.Episodes
			epProp.Absolute = p.Absolute
			epProp.Coordinates = p.Coordinates
		}
		if !keepEpisodes {
			if err := s.replaceEpisodesTx(ctx, tx, f.ID, epProp); err != nil {
				return err
			}
		}
		if err := s.addMembershipTx(ctx, tx, root.LibraryID, key); err != nil {
			return err
		}
		if key != 0 || previousKey != 0 {
			*touched = true
		}
		if previousKey != 0 && previousKey != key {
			// The row now claims the new key, so excluding it is correct below.
			if err := s.dropMembershipIfLastTx(ctx, tx, root.LibraryID, previousKey, f.ID); err != nil {
				return err
			}
		}
		return nil
	default:
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='needs_look', match_source=?, arr_evidence=?,
			confidence=?, match_kind=?, title_key=0, tmdb=0, imdb='', tvdb=0, anidb=0, season=-1,
			edition=?, version_group=?, extra_type=?, extra_of=?, updated_at=? WHERE id=?`,
			p.Source, p.arrEvidence, p.Confidence, p.Kind, p.Edition, p.VersionGroup, p.ExtraType, p.ExtraOf, now, f.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM local_file_episodes WHERE file_id=?`, f.ID); err != nil {
			return err
		}
		if err := s.deletePersonalTx(ctx, tx, root.LibraryID, f.ID); err != nil {
			return err
		}
	}
	if previousKey != 0 {
		*touched = true
		return s.dropMembershipIfLastTx(ctx, tx, root.LibraryID, previousKey, f.ID)
	}
	return nil
}

func (s *Service) replaceEpisodesTx(ctx context.Context, tx *sql.Tx, fileID int64, p Proposal) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM local_file_episodes WHERE file_id=?`, fileID); err != nil {
		return err
	}
	coords := p.Coordinates
	if len(coords) == 0 {
		for i, ep := range p.Episodes {
			abs := 0
			if i < len(p.Absolute) {
				abs = p.Absolute[i]
			}
			coords = append(coords, EpisodeRef{Season: p.Season, Episode: ep, Absolute: abs})
		}
	}
	for _, ep := range coords {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_file_episodes(file_id, season, episode, absolute)
			VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, fileID, ep.Season, ep.Episode, ep.Absolute); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) replaceSidecarsTx(ctx context.Context, tx *sql.Tx, fileID int64, sidecars []Sidecar) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM local_sidecars WHERE file_id=?`, fileID); err != nil {
		return err
	}
	for _, sc := range sidecars {
		rel, err := NormalizeRelPath(sc.RelPath)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_sidecars(file_id, relpath, language, forced, sdh, is_default)
			VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
			fileID, rel, sc.Language, b2i(sc.Forced), b2i(sc.SDH), b2i(sc.Default)); err != nil {
			return err
		}
	}
	// Preserve the original path for every issued ID, including paths that
	// have disappeared. The enclosing video update serializes these writes.
	_, err := tx.ExecContext(ctx, `INSERT INTO local_sidecar_ids(file_id, relpath, sidecar_id)
		SELECT sc.file_id, sc.relpath, ROW_NUMBER() OVER (ORDER BY sc.relpath) +
			COALESCE((SELECT MAX(sidecar_id) FROM local_sidecar_ids WHERE file_id=?), -1)
		FROM local_sidecars sc
		WHERE sc.file_id=? AND `+textSidecarSQL+`
		AND NOT EXISTS (SELECT 1 FROM local_sidecar_ids i WHERE i.file_id=sc.file_id AND i.relpath=sc.relpath)`,
		fileID, fileID)
	return err
}

func (s *Service) replacePartsTx(ctx context.Context, tx *sql.Tx, root Root, f File, parts []string, touched *bool) error {
	parts, err := retainedStackParts(ctx, tx, f, parts)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM local_file_parts WHERE file_id=?`, f.ID); err != nil {
		return err
	}
	for i, part := range parts {
		rel, err := NormalizeRelPath(part)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_file_parts(file_id, ord, relpath) VALUES(?,?,?) ON CONFLICT DO NOTHING`,
			f.ID, i, rel); err != nil {
			return err
		}
		if rel == f.RelPath {
			continue
		}
		member, ok, err := s.getFileByPathTx(ctx, tx, root.ID, rel)
		if err != nil {
			return err
		}
		if !ok || member.Manual || member.MatchState == StateIgnored {
			continue
		}
		// Retire any independently indexed release in the same transaction
		// that publishes the stack.
		if err := s.clearMatchTx(ctx, tx, member, root.LibraryID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM local_file_parts WHERE file_id=?`, member.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='ignored' WHERE id=?`, member.ID); err != nil {
			return err
		}
		*touched = *touched || member.TitleKey != 0
	}
	return nil
}

func conflictsWithMatch(f File, c Candidate) bool {
	return (f.TMDB != 0 && c.TMDB != 0 && f.TMDB != c.TMDB) ||
		(f.IMDB != "" && c.IMDB != "" && f.IMDB != c.IMDB) ||
		(f.TVDB != 0 && c.TVDB != 0 && f.TVDB != c.TVDB) ||
		(f.AniDB != 0 && c.AniDB != 0 && f.AniDB != c.AniDB)
}

func personalChain(rel string) []string {
	d := path.Dir(rel)
	if d == "." || d == "/" {
		return []string{}
	}
	return strings.Split(d, "/")
}

// personalTitle is the file name without its extension, lightly cleaned.
func personalTitle(rel string) string {
	base := path.Base(rel)
	if ext := path.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	base = strings.NewReplacer("_", " ", ".", " ").Replace(base)
	return strings.Join(strings.Fields(base), " ")
}

// SidecarsOf returns a file's stored sidecars.
func (s *Service) SidecarsOf(ctx context.Context, fileID int64) ([]Sidecar, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT relpath, language, forced, sdh, is_default FROM local_sidecars WHERE file_id=? ORDER BY relpath`, fileID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Sidecar
	for rows.Next() {
		var sc Sidecar
		var forced, sdh, def int
		if err := rows.Scan(&sc.RelPath, &sc.Language, &forced, &sdh, &def); err != nil {
			return nil, err
		}
		sc.Forced, sc.SDH, sc.Default = forced != 0, sdh != 0, def != 0
		out = append(out, sc)
	}
	return out, rows.Err()
}

// PartsOf returns the stored paths of a file's stacked parts in order.
func (s *Service) PartsOf(ctx context.Context, fileID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT relpath FROM local_file_parts WHERE file_id=? ORDER BY ord`, fileID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
