package localmedia

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// GUIDPrefix namespaces native local-file references.
const GUIDPrefix = "local-file:"

func GUIDFor(fileID int64) string { return GUIDPrefix + strconv.FormatInt(fileID, 10) }

// ReleaseGUID binds a playback selection to the file's scanned version and
// current title and episode mapping. A pure move keeps the same selection.
func (f File) ReleaseGUID() string {
	h := sha256.New()
	version := f.IdentityVersion()
	fmt.Fprintf(h, "%d/%d/%d/%d/%d/%q/%q/%d/%d/%q/%d/%d/%d/%q/",
		version.Size, timeNano(version.ModTime), version.Key.Volume, version.Key.Index, f.Kind,
		f.MatchState, f.MatchKind, f.TitleKey, f.TMDB, f.IMDB, f.TVDB, f.AniDB, f.Season, f.ExtraType)
	for _, ep := range f.Episodes {
		fmt.Fprintf(h, "%d/%d/%d/", ep.Season, ep.Episode, ep.Absolute)
	}
	return fmt.Sprintf("%s:%x", GUIDFor(f.ID), h.Sum(nil))
}

// ReleaseIDFor returns the deterministic release ID for a local-file GUID.
func ReleaseIDFor(guid string) string {
	return fmt.Sprintf("local:%x", sha256.Sum256([]byte(guid)))
}

// ParseGUID extracts the file id from a local-file GUID.
func ParseGUID(guid string) (int64, bool) {
	rest, ok := strings.CutPrefix(guid, GUIDPrefix)
	if !ok {
		return 0, false
	}
	rawID, _, _ := strings.Cut(rest, ":")
	id, err := strconv.ParseInt(rawID, 10, 64)
	return id, err == nil && id > 0
}

// identityMatchCTE builds a UNION CTE over only the non-zero identity keys
// present in id. Each branch repeats the partial-index predicate so SQLite
// and PostgreSQL use covering index searches rather than scanning local_files.
func identityMatchCTE(id TitleIdentity) (string, []any, bool) {
	var branches []string
	var args []any
	if id.Key != 0 {
		branches = append(branches, `SELECT id FROM local_files WHERE match_state='matched' AND title_key<>0 AND title_key=?`)
		args = append(args, int64(id.Key))
	}
	if id.TMDB != 0 {
		branches = append(branches, `SELECT id FROM local_files WHERE match_state='matched' AND tmdb<>0 AND tmdb=?`)
		args = append(args, id.TMDB)
	}
	if id.IMDB != "" {
		branches = append(branches, `SELECT id FROM local_files WHERE match_state='matched' AND imdb<>'' AND imdb=?`)
		args = append(args, id.IMDB)
	}
	if id.TVDB != 0 {
		branches = append(branches, `SELECT id FROM local_files WHERE match_state='matched' AND tvdb<>0 AND tvdb=?`)
		args = append(args, id.TVDB)
	}
	if id.AniDB != 0 {
		branches = append(branches, `SELECT id FROM local_files WHERE match_state='matched' AND anidb<>0 AND anidb=?`)
		args = append(args, id.AniDB)
	}
	if len(branches) == 0 {
		return "", nil, false
	}
	return `WITH matches(id) AS (` + strings.Join(branches, ` UNION `) + `) `, args, true
}

func (s *Service) effectiveAllowedLibraries(ctx context.Context, matchKind string) ([]core.LibraryID, bool) {
	allowed, restricted := core.CatalogViewerAllowedLibraries(ctx)
	if !restricted {
		return nil, false
	}
	if matchKind == "" || s.expandAllowedLibraries == nil {
		return allowed, true
	}
	extra := s.expandAllowedLibraries(ctx, allowed, matchKind)
	if len(extra) == 0 {
		return allowed, true
	}
	out := slices.Clone(allowed)
	for _, id := range extra {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, true
}

func (s *Service) appendAllowedLibrariesFilter(ctx context.Context, matchKind, q string, args []any) (string, []any) {
	allowed, restricted := s.effectiveAllowedLibraries(ctx, matchKind)
	if !restricted {
		return q, args
	}
	placeholders := make([]string, len(allowed))
	for i, libID := range allowed {
		placeholders[i] = "?"
		args = append(args, int64(libID))
	}
	return q + ` AND r.library_id IN (` + strings.Join(placeholders, ",") + `)`, args
}

// eligibleReleaseIDs seeks by identity first, then checks file status, access,
// and (for an episode) the requested coordinate.
func (s *Service) eligibleReleaseIDs(ctx context.Context, id TitleIdentity, season, episode int, online bool) (string, []any, bool) {
	cte, args, ok := identityMatchCTE(id)
	if !ok {
		return "", nil, false
	}
	onlineCondition := "=0"
	if online {
		onlineCondition = "<>0"
	}
	q := cte + `, eligible(id) AS (
		SELECT f.id FROM matches m
		JOIN local_files f ON f.id=m.id
		JOIN local_roots r ON r.id=f.root_id` + RootNodeJoinSQL + `
		WHERE ` + RootOnlineSQL + onlineCondition + ` AND f.match_state='matched' AND f.missing_since=0 AND f.unreadable=0 AND (f.size>0 OR f.kind=?)
		AND f.kind IN (?, ?, ?) AND f.extra_type='' AND f.match_kind=?`
	matchKind := "movie"
	if season >= 0 {
		matchKind = "episode"
	}
	args = append(args, s.nodeID, int(KindDisc), int(KindVideo), int(KindDisc), int(KindStrm), matchKind)
	if season >= 0 {
		q += ` AND EXISTS (SELECT 1 FROM local_file_episodes e WHERE e.file_id=f.id AND e.season=? AND e.episode=?)`
		args = append(args, season, episode)
	}
	q, args = s.appendAllowedLibrariesFilter(ctx, matchKind, q, args)
	return q + `) `, args, true
}

// LocalReleases offers the matched local files for a movie (season < 0) or
// an episode. The query hydrates coordinates for each eligible file to bind its playback selection.
func (s *Service) LocalReleases(ctx context.Context, id TitleIdentity, season, episode int) ([]core.Release, error) {
	key := releaseIdentity{id, season, episode}
	if page, ok := ctx.Value(releasePageKey{}).(releasePage); ok && page.service == s &&
		page.viewer == core.CatalogViewerID(ctx) {
		allowed, _ := core.CatalogViewerAllowedLibraries(ctx)
		if slices.Equal(allowed, page.allowed) {
			if result, found := page.releases[key]; found {
				if page.err != nil {
					return nil, page.err
				}
				return slices.Clone(result), page.failures[key]
			}
		}
	}
	if reqmemo.Active(ctx) {
		if online, err := s.hasOnlineReleaseRoots(ctx); err == nil && !online {
			return nil, nil
		}
	}
	cte, args, ok := s.eligibleReleaseIDs(ctx, id, season, episode, true)
	if !ok {
		return nil, nil
	}
	q := cte + releaseFilesSQL(season >= 0)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hits, err := scanReleaseHits(rows, false)
	rows.Close()
	if err != nil {
		return nil, err
	}
	stacks, err := s.releaseStacks(ctx, hits)
	if err != nil {
		return nil, err
	}
	return buildLocalReleases(key, hits[0], stacks)
}

func releaseFilesSQL(episode bool) string {
	const files = ` FROM eligible e JOIN (SELECT ` + fileCols + ` FROM local_files) f ON f.id=e.id
        JOIN local_roots r ON r.id=f.root_id`
	const fields = `SELECT f.*, r.library_id, r.path, r.device_id, `
	if episode {
		return fields + `COALESCE(ep.season, -1) AS episode_season, COALESCE(ep.episode, 0) AS episode_number, COALESCE(ep.absolute, 0) AS episode_absolute` + files + `
			LEFT JOIN local_file_episodes ep ON ep.file_id=f.id`
	}
	return fields + `-1 AS episode_season, 0 AS episode_number, 0 AS episode_absolute` + files
}

type releaseIdentity struct {
	id              TitleIdentity
	season, episode int
}

type physicalRelease struct {
	device, path, parts string
	key                 FileKey
	size, mtime         int64
	kind                Kind
}

type releaseHit struct {
	File
	library  core.LibraryID
	physical physicalRelease
	rootPath string
}

// scanReleaseHits groups rows by request slot and file, then orders each
// slot's files largest first with their episodes in order. The queries carry
// no ORDER BY: sorting the handful of hits here keeps the database from
// building a sort whose estimate grows with the whole local file table.
func scanReleaseHits(rows *sql.Rows, batched bool) (map[int][]releaseHit, error) {
	type fileSlot struct {
		slot int
		id   int64
	}
	hits := map[int][]releaseHit{}
	index := map[fileSlot]int{}
	for rows.Next() {
		var ep EpisodeRef
		var physical physicalRelease
		var library core.LibraryID
		var rootPath string
		var slot int
		extra := []any{&library, &rootPath, &physical.device, &ep.Season, &ep.Episode, &ep.Absolute}
		if batched {
			extra = append(extra, &slot)
		}
		f, err := scanFile(rows, extra...)
		if err != nil {
			return nil, err
		}
		at, seen := index[fileSlot{slot, f.ID}]
		if !seen {
			physical.key, physical.size, physical.mtime, physical.kind = f.Key, f.Size, timeNano(f.ModTime), f.Kind
			if f.Key.Index == 0 {
				disk := f.DiskRelPath
				if disk == "" {
					disk = f.RelPath
				}
				physical.path = filepath.Join(rootPath, filepath.FromSlash(disk))
			}
			at = len(hits[slot])
			index[fileSlot{slot, f.ID}] = at
			hits[slot] = append(hits[slot], releaseHit{File: f, library: library, physical: physical, rootPath: rootPath})
		}
		if ep.Season >= 0 {
			hit := &hits[slot][at]
			hit.Episodes = append(hit.Episodes, ep)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, group := range hits {
		slices.SortFunc(group, func(a, b releaseHit) int {
			if c := cmp.Compare(b.Size, a.Size); c != 0 {
				return c
			}
			return cmp.Compare(a.ID, b.ID)
		})
		for i := range group {
			slices.SortFunc(group[i].Episodes, func(a, b EpisodeRef) int {
				if c := cmp.Compare(a.Season, b.Season); c != 0 {
					return c
				}
				return cmp.Compare(a.Episode, b.Episode)
			})
		}
	}
	return hits, nil
}

func (s *Service) releaseStacks(ctx context.Context, groups map[int][]releaseHit) (map[int64]stackResult, error) {
	seen := map[int64]bool{}
	var files []int64
	for _, hits := range groups {
		for _, hit := range hits {
			if !seen[hit.ID] {
				seen[hit.ID] = true
				files = append(files, hit.ID)
			}
		}
	}
	return s.stackManifests(ctx, files)
}

func buildLocalReleases(identity releaseIdentity, hits []releaseHit, stacks map[int64]stackResult) ([]core.Release, error) {
	id, season, episode := identity.id, identity.season, identity.episode
	var out []core.Release
	type libraryFile struct {
		library core.LibraryID
		file    physicalRelease
	}
	seen := make(map[libraryFile]bool, len(hits))
	for _, h := range hits {
		name := path.Base(h.RelPath)
		info := releaseparse.Parse(name)
		if h.Edition != "" {
			info.Edition = h.Edition
		}
		size := h.Size
		if h.Kind == KindStrm {
			// A .strm is a link: its byte size says nothing about the
			// media, and a tiny size would read as a sample.
			size = 0
		}
		if p, ok := ParseProbe(h.Probe); ok {
			p.ApplyTo(&info)
			if size <= 0 && p.Info.Size > 0 {
				size = p.Info.Size // disc folder: probed feature size
			}
		}
		result := stacks[h.ID]
		stack, err := result.manifest, result.err
		if errors.Is(err, core.ErrNotAvailable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(stack.members) > 0 {
			size = stack.size
			var paths []string
			for _, member := range stack.members {
				paths = append(paths, filepath.Join(h.rootPath, filepath.FromSlash(member.diskPath)))
			}
			h.physical.parts = strings.Join(paths, "\x00")
		}
		binding := libraryFile{h.library, h.physical}
		if seen[binding] {
			continue
		}
		seen[binding] = true
		var coordinate core.EpisodeNumber
		category := 2000
		if h.MatchKind == "episode" {
			category = 5000
			coordinate = core.EpisodeNumber{Season: season, Episode: episode}
			info.Seasons = []int{season}
			info.AbsoluteEpisodes = nil
			info.Episodes = nil
			for _, ep := range h.Episodes {
				if ep.Season != season {
					continue
				}
				if ep.Episode > 0 {
					info.Episodes = append(info.Episodes, ep.Episode)
				}
				if ep.Absolute > 0 {
					info.AbsoluteEpisodes = append(info.AbsoluteEpisodes, ep.Absolute)
				}
			}
			if len(info.Episodes) == 0 && episode > 0 {
				info.Episodes = []int{episode}
			}
			info.FullSeason, info.AirDate = false, ""
		}
		guid := stack.releaseGUID(h.File)
		file := h.physical
		fileIdentity := sha256.Sum256(fmt.Appendf(nil, "%q/%q/%q/%d/%d/%d/%d/%d",
			file.device, file.path, file.parts, file.key.Volume, file.key.Index, file.size, file.mtime, file.kind))
		out = append(out, core.Release{
			ID:   ReleaseIDFor(guid),
			GUID: guid, Name: name, Indexer: "Local files", Protocol: "direct",
			Size: size, Info: info, Category: category, LocalEpisode: coordinate,
			LocalFileIdentity: string(fileIdentity[:]),
			TitleIDs:          core.IDs{TMDB: id.TMDB, IMDB: id.IMDB, TVDB: id.TVDB}, TitleIDsEchoed: true,
			PubDate: h.ModTime, Grabs: 1_000_000,
		})
	}
	return out, nil
}

type releasePageKey struct{}
type releaseMediaFacts struct {
	info  core.MediaInfo
	found bool
}

type releasePage struct {
	service    *Service
	viewer     int64
	allowed    []core.LibraryID
	releases   map[releaseIdentity][]core.Release
	failures   map[releaseIdentity]error
	sidecars   map[int64][]core.StreamInfo
	sidecarErr error
	media      map[int64]releaseMediaFacts
	err        error
}

// hasOnlineReleaseRoots reports whether any folder is online, from memory. A
// folder is added inside the caller's transaction (AddFolderSources), so
// nothing here sees the commit. Once this process has added one, "none" is
// therefore asked again each time and only "some" is remembered; every other
// change of a folder goes through notifyAvailabilityChanged after its commit.
func (s *Service) hasOnlineReleaseRoots(ctx context.Context) (bool, error) {
	load := func() (bool, error) {
		var found bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM local_roots r`+
			RootNodeJoinSQL+` WHERE `+RootOnlineSQL+`<>0)`, s.nodeID).Scan(&found)
		return found, err
	}
	online, err := s.onlineRoots.Read(ctx, load)
	if err != nil || online || !s.folderAdded.Load() {
		return online, err
	}
	online, err = load()
	if online {
		s.onlineRoots.Invalidate()
	}
	return online, err
}

// WithReleasePage preloads local versions for a page using the same indexed
// identity, coordinate and access predicates as the single-title lookup.
func (s *Service) WithReleasePage(ctx context.Context, viewer *core.Viewer, requests []core.SearchRequest) context.Context {
	if s == nil || len(requests) == 0 {
		return ctx
	}
	readCtx := core.WithCatalogViewer(ctx, viewer)
	allowed, _ := core.CatalogViewerAllowedLibraries(readCtx)
	page := releasePage{
		service: s, viewer: core.CatalogViewerID(readCtx), allowed: allowed,
		releases: map[releaseIdentity][]core.Release{}, failures: map[releaseIdentity]error{},
		media: map[int64]releaseMediaFacts{},
	}
	var identities []releaseIdentity
	for _, req := range requests {
		if id, season, episode, ok := identityForSearch(req); ok && !req.ReleaseAliasesOnly {
			key := releaseIdentity{id, season, episode}
			if _, seen := page.releases[key]; !seen {
				page.releases[key] = nil
				identities = append(identities, key)
			}
		}
	}
	online, err := s.hasOnlineReleaseRoots(readCtx)
	if err != nil {
		page.err = err
	} else if online && len(identities) > 0 {
		page.err = s.loadReleasePage(readCtx, identities, page)
	}
	if page.err == nil && reqmemo.PageSnapshot(ctx) {
		page.sidecars = make(map[int64][]core.StreamInfo)
		var files []int64
		for _, releases := range page.releases {
			for _, release := range releases {
				id, ok := ParseGUID(release.GUID)
				if _, seen := page.sidecars[id]; ok && !seen {
					files = append(files, id)
					page.sidecars[id] = nil
				}
			}
		}
		page.sidecarErr = s.readSidecarStreams(ctx, files, page.sidecars)
	}
	return context.WithValue(ctx, releasePageKey{}, page)
}

// loadReleasePage drives the existing identity indexes from the requested
// keys. The SQL text stays fixed as the mix and number of title IDs change.
func (s *Service) loadReleasePage(ctx context.Context, identities []releaseIdentity, page releasePage) error {
	type target struct {
		Slot    int    `json:"slot"`
		Key     int64  `json:"title_key"`
		TMDB    int64  `json:"tmdb"`
		IMDB    string `json:"imdb"`
		TVDB    int64  `json:"tvdb"`
		AniDB   int64  `json:"anidb"`
		Season  int    `json:"season"`
		Episode int    `json:"episode"`
	}
	targets := make([]target, len(identities))
	for i, key := range identities {
		id := key.id
		targets[i] = target{i, int64(id.Key), id.TMDB, id.IMDB, id.TVDB, id.AniDB, key.season, key.episode}
	}
	encoded, _ := json.Marshal(targets)
	requested := `SELECT json_extract(value,'$.slot'), json_extract(value,'$.title_key'), json_extract(value,'$.tmdb'),
		json_extract(value,'$.imdb'), json_extract(value,'$.tvdb'), json_extract(value,'$.anidb'),
		json_extract(value,'$.season'), json_extract(value,'$.episode') FROM json_each(?)`
	libraries := `SELECT value FROM json_each(?)`
	unrestricted := `NOT ?`
	postgres := store.DialectOf(s.db) == store.Postgres
	// SQLite preserves CROSS JOIN order. PostgreSQL needs correlated
	// subqueries that cannot be flattened into catalogue-wide joins.
	filesAndRoots := `CROSS JOIN (SELECT ` + fileCols + ` FROM local_files) f ON f.id=m.id
		CROSS JOIN local_roots r ON r.id=f.root_id` + RootNodeJoinSQL + `
		LEFT JOIN local_file_episodes ep ON w.season>=0 AND ep.file_id=f.id`
	if postgres {
		requested = `SELECT * FROM json_to_recordset(CAST(? AS JSON)) AS target(slot INTEGER,title_key BIGINT,tmdb BIGINT,
			imdb TEXT,tvdb BIGINT,anidb BIGINT,season INTEGER,episode INTEGER)`
		libraries = `SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))`
		// The store's PostgreSQL driver binds Go booleans as integer flags.
		unrestricted = `?=0`
		filesAndRoots = `CROSS JOIN LATERAL (SELECT ` + fileCols + ` FROM local_files WHERE id=m.id OFFSET 0) f
		CROSS JOIN LATERAL (SELECT * FROM local_roots WHERE id=f.root_id OFFSET 0) r
		LEFT JOIN LATERAL (SELECT online FROM local_node_roots WHERE root_id=r.id AND node_id=? AND path=r.path OFFSET 0) nr ON TRUE
		LEFT JOIN LATERAL (SELECT season, episode, absolute FROM local_file_episodes WHERE w.season>=0 AND file_id=f.id OFFSET 0) ep ON TRUE`
	}
	var matches []string
	for _, column := range []string{"title_key", "tmdb", "imdb", "tvdb", "anidb"} {
		nonzero := "<>0"
		if column == "imdb" {
			nonzero = "<>''"
		}
		where := ` WHERE f.match_state='matched' AND f.` + column + nonzero + ` AND f.` + column + `=w.` + column
		branch := `SELECT w.slot,f.id FROM requested w CROSS JOIN local_files f INDEXED BY local_files_` + column + where
		if postgres {
			branch = `SELECT w.slot,hit.id FROM requested w CROSS JOIN LATERAL (SELECT f.id FROM local_files f` + where + ` OFFSET 0) hit`
		}
		matches = append(matches, branch)
	}
	movies, restricted := s.effectiveAllowedLibraries(ctx, "movie")
	episodes, _ := s.effectiveAllowedLibraries(ctx, "episode")
	movieLibraries, _ := json.Marshal(append([]core.LibraryID{}, movies...))
	episodeLibraries, _ := json.Marshal(append([]core.LibraryID{}, episodes...))
	q := `WITH requested(slot,title_key,tmdb,imdb,tvdb,anidb,season,episode) AS MATERIALIZED (` + requested + `),
		matches(slot,id) AS MATERIALIZED (` + strings.Join(matches, ` UNION `) + `)
		SELECT f.*, r.library_id,r.path,r.device_id,
			COALESCE(ep.season,-1),COALESCE(ep.episode,0),COALESCE(ep.absolute,0),w.slot
		FROM matches m JOIN requested w ON w.slot=m.slot
		` + filesAndRoots + `
		WHERE ` + RootOnlineSQL + `<>0 AND f.match_state='matched' AND f.missing_since=0 AND f.unreadable=0 AND (f.size>0 OR f.kind=?)
		AND f.kind IN (?,?,?) AND f.extra_type=''
		AND ((w.season<0 AND f.match_kind='movie' AND (` + unrestricted + ` OR r.library_id IN (` + libraries + `)))
			OR (w.season>=0 AND f.match_kind='episode' AND (` + unrestricted + ` OR r.library_id IN (` + libraries + `))
				AND EXISTS (SELECT 1 FROM local_file_episodes e WHERE e.file_id=f.id AND e.season=w.season AND e.episode=w.episode LIMIT 1 OFFSET 0)))`
	rows, err := store.CatalogueReader(ctx, s.db).QueryContext(ctx, q, string(encoded), s.nodeID, int(KindDisc), int(KindVideo), int(KindDisc), int(KindStrm),
		restricted, string(movieLibraries), restricted, string(episodeLibraries))
	if err != nil {
		return err
	}
	hits, err := scanReleaseHits(rows, true)
	rows.Close()
	if err != nil {
		return err
	}
	stacks, err := s.releaseStacks(ctx, hits)
	if err != nil {
		return err
	}
	seen := make(map[int64]bool)
	for slot, key := range identities {
		for _, hit := range hits[slot] {
			if seen[hit.ID] {
				continue
			}
			seen[hit.ID] = true
			var facts releaseMediaFacts
			result := stacks[hit.ID]
			if result.err == nil {
				facts.info, facts.found = localFileMediaInfo(hit.File, result.manifest)
			}
			page.media[hit.ID] = facts
		}
		releases, err := buildLocalReleases(key, hits[slot], stacks)
		if err != nil {
			page.failures[key] = err
			continue
		}
		page.releases[key] = releases
	}
	return nil
}

// HasLocalFile checks whether the title has a ready indexed release.
func (s *Service) HasLocalFile(ctx context.Context, id TitleIdentity, season, episode int) bool {
	if reqmemo.PageSnapshot(ctx) {
		if online, err := s.hasOnlineReleaseRoots(ctx); err == nil && !online {
			return false
		}
	}
	cte, args, ok := s.eligibleReleaseIDs(ctx, id, season, episode, true)
	if !ok {
		return false
	}
	load := func() (bool, error) { return s.hasEligibleFile(ctx, cte, args) }
	if !reqmemo.PageSnapshot(ctx) {
		found, _ := load()
		return found
	}
	found, _ := reqmemo.Snapshot(ctx, fmt.Sprintf("localmedia:eligible:%p:%s:%#v", s, cte, args), load)
	return found
}

func (s *Service) hasEligibleFile(ctx context.Context, cte string, args []any) (bool, error) {
	rows, err := s.db.QueryContext(ctx, cte+`SELECT id FROM eligible`, args...)
	if err != nil {
		return false, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return false, err
		}
		ids = append(ids, id)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	stacks, err := s.stackManifests(ctx, ids)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		if stacks[id].err == nil {
			return true, nil
		}
	}
	return false, nil
}

func identityForSearch(req core.SearchRequest) (TitleIdentity, int, int, bool) {
	switch req.Type {
	case core.TypeMovie:
		return IdentityFromIDs(req.IDs, "movie"), -1, 0, true
	case core.TypeEpisode:
		return IdentityFromIDs(req.IDs, "episode"), req.Season, req.Episode, true
	}
	return TitleIdentity{}, 0, 0, false
}

// ReleasesForSearch adapts LocalReleases to a resolver SearchRequest, the
// shape the Arr local-file lookup takes today (App.arrLocalReleases).
// Errors are swallowed to "no local files" so playback falls back.
func (s *Service) ReleasesForSearch(ctx context.Context, req core.SearchRequest) []core.Release {
	if s == nil || req.ReleaseAliasesOnly || ctx.Err() != nil {
		return nil
	}
	id, season, episode, ok := identityForSearch(req)
	if !ok {
		return nil
	}
	rels, err := s.LocalReleases(ctx, id, season, episode)
	if err != nil {
		s.log.DebugContext(ctx, "local releases lookup failed", "err", err)
		return nil
	}
	// Arr local releases carry the catalogue title/year; do the same so the
	// resolver's title checks see the title it asked for.
	for i := range rels {
		rels[i].Info.Title, rels[i].Info.Year = req.Title, req.Year
		rels[i].TitleIDs = req.IDs
	}
	return rels
}

// HasLocalFileForSearch is the SearchRequest presence adapter.
func (s *Service) HasLocalFileForSearch(ctx context.Context, req core.SearchRequest) bool {
	if s == nil || req.ReleaseAliasesOnly || ctx.Err() != nil {
		return false
	}
	id, season, episode, ok := identityForSearch(req)
	return ok && s.HasLocalFile(ctx, id, season, episode)
}

// HasOfflineFileForSearch reports a matching, viewer-authorized file on an
// offline root. Use it for the failure reason after other sources are tried.
func (s *Service) HasOfflineFileForSearch(ctx context.Context, req core.SearchRequest) bool {
	return len(s.offlineRootsForSearch(ctx, req)) != 0
}

func (s *Service) offlineRootsForSearch(ctx context.Context, req core.SearchRequest) []int64 {
	if req.ReleaseAliasesOnly || ctx.Err() != nil {
		return nil
	}
	id, season, episode, ok := identityForSearch(req)
	if !ok {
		return nil
	}
	cte, args, ok := s.eligibleReleaseIDs(ctx, id, season, episode, false)
	if !ok {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, cte+`SELECT DISTINCT f.root_id FROM eligible e JOIN local_files f ON f.id=e.id ORDER BY f.root_id`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var roots []int64
	for rows.Next() {
		var rootID int64
		if err := rows.Scan(&rootID); err != nil {
			return nil
		}
		roots = append(roots, rootID)
	}
	if rows.Err() != nil {
		return nil
	}
	return roots
}

// CheckPlaybackRelease rechecks catalog access and root state before admitting
// a cached local payload to the playback engine.
func (s *Service) CheckPlaybackRelease(ctx context.Context, release core.Release) error {
	id, ok := ParseGUID(release.GUID)
	if !ok || release.ID != ReleaseIDFor(release.GUID) {
		return core.ErrSourceUnavailable
	}
	_, _, file, err := s.playbackFilePath(ctx, id)
	if errors.Is(err, ErrRootOffline) {
		return core.ErrLocalRootOffline
	}
	if err != nil || file.Unreadable {
		return core.ErrSourceUnavailable
	}
	return nil
}

// AbsolutePath returns the resolved path for a permitted, available file.
func (s *Service) AbsolutePath(ctx context.Context, fileID int64) (string, Root, File, error) {
	full, root, f, err := s.libraryFilePath(ctx, fileID)
	if err != nil {
		return "", root, f, err
	}
	resolved, err := s.linkResolver(ctx, root).Resolve(full)
	return resolved, root, f, err
}

// libraryFilePath validates access and returns the file's name in its library.
func (s *Service) libraryFilePath(ctx context.Context, fileID int64) (string, Root, File, error) {
	var root Root
	var online, network int
	f, err := scanFile(s.db.QueryRowContext(ctx, `SELECT f.*, r.id, r.library_id, r.path, r.link_mount, r.binding_generation, COALESCE(nr.network, r.network), `+RootOnlineSQL+`
		FROM (SELECT `+fileCols+` FROM local_files WHERE id=?) f
		JOIN local_roots r ON r.id=f.root_id`+RootNodeJoinSQL, fileID, s.nodeID),
		&root.ID, &root.LibraryID, &root.Path, &root.LinkMount, &root.generation, &network, &online)
	if errors.Is(err, sql.ErrNoRows) {
		return "", Root{}, File{}, ErrNotFound
	}
	if err != nil {
		return "", Root{}, File{}, err
	}
	root.Online, root.Network = online != 0, network != 0
	matchKind := ""
	if f.MatchState == StateMatched && (f.MatchKind == "movie" || f.MatchKind == "episode") {
		matchKind = f.MatchKind
	}
	if allowed, restricted := s.effectiveAllowedLibraries(ctx, matchKind); restricted && !slices.Contains(allowed, root.LibraryID) {
		return "", Root{}, File{}, ErrNotFound
	}
	if !root.Online {
		return "", root, f, ErrRootOffline
	}
	if !f.MissingSince.IsZero() || f.indexed.IndexRevision != "" && f.Unreadable {
		return "", root, f, core.ErrSourceUnavailable
	}
	onDisk := f.DiskRelPath
	if onDisk == "" {
		onDisk = f.RelPath
	}
	onDisk, err = validateDiskRelPath(onDisk)
	if err != nil {
		return "", root, f, err
	}
	full := filepath.Join(root.Path, filepath.FromSlash(onDisk))
	return full, root, f, nil
}

// CheckIndexedRelease validates a local release without opening its media.
func (s *Service) CheckIndexedRelease(ctx context.Context, guid, releaseID string) error {
	fileID, ok := ParseGUID(guid)
	if !ok {
		return core.ErrNotAvailable
	}
	full, root, file, err := s.playbackFilePath(ctx, fileID)
	if err != nil {
		return err
	}
	stack, err := s.stackManifest(ctx, fileID)
	if err != nil {
		return err
	}
	if err := s.validateRelease(ctx, file, stack, guid, releaseID); err != nil {
		return err
	}
	links := s.linkResolver(ctx, root)
	check := func(name string, kind Kind) error {
		target, err := links.Resolve(name)
		if err != nil {
			return err
		}
		info, err := os.Stat(target)
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0444 == 0 || !info.Mode().IsRegular() && !(kind == KindDisc && info.IsDir()) {
			return core.ErrSourceUnavailable
		}
		return nil
	}
	if len(stack.members) == 0 {
		return check(full, file.Kind)
	}
	for _, member := range stack.members {
		if err := check(filepath.Join(root.Path, filepath.FromSlash(member.diskPath)), member.kind); err != nil {
			return err
		}
	}
	return nil
}

// validateRelease checks the same file observation used to resolve the path.
func (s *Service) validateRelease(ctx context.Context, f File, stack stackManifest, guid, releaseID string) error {
	if f.Unreadable || (f.MatchState != StateMatched && f.MatchState != StatePersonal) {
		return core.ErrNotAvailable
	}
	if f.MatchKind == "episode" {
		episodes, err := s.fileEpisodes(ctx, f.ID)
		if err != nil {
			return err
		}
		f.Episodes = episodes
	}
	current := stack.releaseGUID(f)
	if guid != "" && guid != current || releaseID != "" && releaseID != ReleaseIDFor(current) {
		return core.ErrNotAvailable
	}
	return nil
}

// OpenFile opens a matched or personal local video/disc file by id for
// playback. Opening is confined to library folders and approved mounts.
// Use OpenSTRM at prepare time to resolve .strm links.
func (s *Service) OpenFile(ctx context.Context, fileID int64) (*os.File, error) {
	return s.openRootRegularFile(ctx, fileID, "", func(k Kind) bool {
		return k == KindVideo || k == KindDisc
	})
}

// OpenSTRM opens a matched or personal .strm link file by id for prepare-time
// URL resolution, enforcing viewer permissions, online root status, and
// symlink containment within library folders and approved mounts.
func (s *Service) OpenSTRM(ctx context.Context, fileID int64) (*os.File, error) {
	if _, err := s.stackManifest(ctx, fileID); err != nil {
		return nil, core.ErrNotAvailable
	}
	return s.openRootRegularFile(ctx, fileID, "", func(k Kind) bool {
		return k == KindStrm
	})
}

func (s *Service) openRootRegularFile(ctx context.Context, fileID int64, guid string, allowKind func(Kind) bool) (*os.File, error) {
	full, root, f, err := s.playbackFilePath(ctx, fileID)
	if err != nil {
		return nil, err
	}
	if deferArrOpen(ctx, f) {
		return nil, core.ErrForegroundOnly
	}
	if f.Unreadable || !allowKind(f.Kind) ||
		(f.MatchState != StateMatched && f.MatchState != StatePersonal) {
		return nil, core.ErrNotAvailable
	}
	if guid != "" {
		if err := s.validateRelease(ctx, f, stackManifest{}, guid, ""); err != nil {
			return nil, err
		}
	}
	of, err := s.fileOpener(ctx, root)(full)
	if err != nil {
		return nil, openError{err}
	}
	fi, err := of.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 {
		_ = of.Close()
		return nil, core.ErrNotAvailable
	}
	return of, nil
}

// OpenGUID opens the video/disc file named by a "local-file:<id>" GUID.
func (s *Service) OpenGUID(ctx context.Context, guid string) (*os.File, error) {
	id, ok := ParseGUID(guid)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	if guid == GUIDFor(id) {
		return s.OpenFile(ctx, id)
	}
	return s.openRootRegularFile(ctx, id, guid, func(k Kind) bool {
		return k == KindVideo || k == KindDisc
	})
}

// OpenSTRMGUID opens the .strm link file named by a "local-file:<id>" GUID.
func (s *Service) OpenSTRMGUID(ctx context.Context, guid string) (*os.File, error) {
	id, ok := ParseGUID(guid)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return s.openRootRegularFile(ctx, id, guid, func(k Kind) bool {
		return k == KindStrm
	})
}

// SetProbe stores wave 2's probe JSON for a file.
func (s *Service) SetProbe(ctx context.Context, fileID int64, probe json.RawMessage) error {
	_, err := s.db.ExecContext(ctx, `UPDATE local_files SET probe=?, probe_failed=0, personal_runtime=?, video_resolution=?, updated_at=? WHERE id=?`,
		string(probe), int64(probeDuration(string(probe))), probeResolution(string(probe)), s.now().Unix(), fileID)
	return err
}

// --- Needs a look ---

// needsLookFile includes failed probes without changing a file's match or
// removing it from its library.
const needsLookFile = `(match_state='needs_look' OR
	(probe_failed<>0 AND missing_since=0 AND match_state<>'ignored'))`

// NeedsLook returns the queue, newest first, capped by limit (owner API).
func (s *Service) NeedsLook(ctx context.Context, libraryID core.LibraryID, limit int) ([]NeedsLookItem, error) {
	return s.needsLook(ctx, libraryID, 0, limit)
}

func (s *Service) needsLook(ctx context.Context, libraryID core.LibraryID, rootID int64, limit int) ([]NeedsLookItem, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT f.id, f.root_id, f.relpath, f.size, f.match_kind, f.match_source, f.confidence
		FROM local_files f JOIN local_roots r ON r.id=f.root_id
		WHERE ` + needsLookFile
	var args []any
	if libraryID != 0 {
		q += ` AND r.library_id=?`
		args = append(args, int64(libraryID))
	}
	if rootID > 0 {
		q += ` AND f.root_id=?`
		args = append(args, rootID)
	}
	q += ` ORDER BY f.updated_at DESC, f.id LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []NeedsLookItem
	for rows.Next() {
		var it NeedsLookItem
		if err := rows.Scan(&it.FileID, &it.RootID, &it.RelPath, &it.Size, &it.MatchKind, &it.Source, &it.Confidence); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		cands, err := s.candidatesOf(ctx, out[i].FileID)
		if err != nil {
			return nil, err
		}
		out[i].Candidates = cands
		if out[i].MatchKind == "episode" {
			f, err := s.GetFile(ctx, out[i].FileID)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			season, episodes, err := s.importedEpisodes(ctx, f)
			if err != nil {
				return nil, err
			}
			if len(episodes) > 0 {
				out[i].Season, out[i].Episodes = &season, episodes
			}
		}
	}
	return out, nil
}

func (s *Service) candidatesOf(ctx context.Context, fileID int64) ([]Candidate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tmdb, imdb, tvdb, anidb, title, year, kind, score
		FROM local_candidates WHERE file_id=? ORDER BY rank`, fileID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Candidate{}
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.TMDB, &c.IMDB, &c.TVDB, &c.AniDB, &c.Title, &c.Year, &c.Kind, &c.Score); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ManualMatch is an owner's own answer for a file: a candidate, bare IDs, or
// "personal"/"ignored". It sticks to the file row across moves.
type ManualMatch struct {
	Candidate *Candidate // pick one of the stored candidates' identities
	Kind      string     // "movie", "episode", "extra", "personal", "ignored"
	Season    int
	Episodes  []int
	Edition   string
}

var errEpisodeMapping = errors.New("Enter a season and one or more episode numbers.")

func validEpisodeMapping(season int, episodes []int) bool {
	return season >= 0 && len(episodes) > 0 && !slices.ContainsFunc(episodes, func(ep int) bool { return ep <= 0 })
}

// ResolveNeedsLook applies an owner's answer to one file.
func (s *Service) ResolveNeedsLook(ctx context.Context, fileID int64, m ManualMatch) error {
	return s.resolveNeedsLook(ctx, fileID, m, false)
}

func (s *Service) resolveNeedsLook(ctx context.Context, fileID int64, m ManualMatch, onlyAutomatic bool) error {
	if m.Kind == "episode" && !validEpisodeMapping(m.Season, m.Episodes) {
		return fmt.Errorf("%w: %w", ErrInvalid, errEpisodeMapping)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if run, _ := ctx.Value(scanEpochKey{}).(*scanRunState); run != nil {
		if err := s.fenceScan(ctx, tx, run.rootID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE local_files SET updated_at=updated_at WHERE id=?`, fileID); err != nil {
		return err
	}
	f, found, err := s.getFileByIDTx(ctx, tx, fileID)
	if err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	if onlyAutomatic && (f.Manual || !f.MissingSince.IsZero()) {
		return nil
	}
	var libraryID core.LibraryID
	if err := tx.QueryRowContext(ctx, `SELECT library_id FROM local_roots WHERE id=?`, f.RootID).Scan(&libraryID); err != nil {
		return err
	}
	now := s.now().Unix()
	var newKey core.RatingKey
	switch m.Kind {
	case "ignored":
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='ignored', match_source='manual',
			confidence=0, match_kind='', title_key=0, tmdb=0, imdb='', tvdb=0, anidb=0, season=-1,
			edition='', version_group='', extra_type='', extra_of='', manual=1, updated_at=? WHERE id=?`,
			now, fileID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM local_file_episodes WHERE file_id=?`, fileID); err != nil {
			return err
		}
		if err := s.deletePersonalTx(ctx, tx, libraryID, fileID); err != nil {
			return err
		}
	case "personal":
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='personal', match_source='manual',
			confidence=0, match_kind='personal', title_key=0, tmdb=0, imdb='', tvdb=0, anidb=0, season=-1,
			edition='', version_group='', extra_type='', extra_of='', manual=1, updated_at=? WHERE id=?`,
			now, fileID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM local_file_episodes WHERE file_id=?`, fileID); err != nil {
			return err
		}
		if err := s.upsertPersonalTx(ctx, tx, libraryID, fileID, timeNano(f.ModTime), personalChain(f.RelPath), personalTitle(f.RelPath)); err != nil {
			return err
		}
	case "movie", "episode", "extra":
		if m.Candidate == nil || (m.Candidate.TMDB == 0 && m.Candidate.IMDB == "" && m.Candidate.TVDB == 0 && m.Candidate.AniDB == 0) {
			return fmt.Errorf("%w: a manual match needs a title id", ErrInvalid)
		}
		c := *m.Candidate
		newKey = titleKeyFor(c, m.Kind)
		season := -1
		if m.Kind != "movie" {
			season = m.Season
		}
		var extraType, extraOf string
		if m.Kind == "extra" {
			extraType, extraOf = f.ExtraType, f.ExtraOf
		}
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='matched', match_source='manual',
			confidence=1, catalogue_pending=CASE WHEN match_state='matched' AND tmdb=? AND match_kind=? AND season=?
				THEN catalogue_pending ELSE 1 END, match_kind=?, title_key=?, tmdb=?, imdb=?, tvdb=?, anidb=?, season=?, edition=?,
			extra_type=?, extra_of=?, manual=1, updated_at=? WHERE id=?`,
			c.TMDB, m.Kind, season, m.Kind, int64(newKey), c.TMDB, c.IMDB, c.TVDB, c.AniDB, season, m.Edition, extraType, extraOf, now, fileID); err != nil {
			return err
		}
		if err := s.deletePersonalTx(ctx, tx, libraryID, fileID); err != nil {
			return err
		}
		epProp := Proposal{Season: m.Season}
		if m.Kind != "movie" {
			epProp.Episodes = m.Episodes
		}
		if err := s.replaceEpisodesTx(ctx, tx, fileID, epProp); err != nil {
			return err
		}
		if err := s.addMembershipTx(ctx, tx, libraryID, newKey); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: unknown match kind %q", ErrInvalid, m.Kind)
	}
	if f.TitleKey != 0 && f.TitleKey != newKey {
		if err := s.dropMembershipIfLastTx(ctx, tx, libraryID, f.TitleKey, fileID); err != nil {
			return err
		}
	}
	if err := s.updateReviewCountTx(ctx, tx, f, m.Kind != "ignored" && f.probeFailed && f.MissingSince.IsZero()); err != nil {
		return err
	}
	if err := publishLocalParts(ctx, tx, store.DialectOf(s.db), []int64{fileID}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if f.TitleKey != 0 || newKey != 0 {
		s.notifyMembershipChanged(libraryID)
	}
	return nil
}

// updateReviewCountTx adjusts only the file's contribution. The scan's
// regular recount still reconciles health counts after bulk changes.
func (s *Service) updateReviewCountTx(ctx context.Context, tx *sql.Tx, before File, needsLook bool) error {
	wasInReview := before.MatchState == StateNeedsLook ||
		(before.probeFailed && before.MissingSince.IsZero() && before.MatchState != StateIgnored)
	if wasInReview == needsLook {
		return nil
	}
	delta := b2i(needsLook) - b2i(wasInReview)
	_, err := tx.ExecContext(ctx, `UPDATE local_roots SET
		needs_look_count=CASE WHEN needs_look_count+?>=0 THEN needs_look_count+? ELSE 0 END,
		updated_at=? WHERE id=?`, delta, delta, s.now().Unix(), before.RootID)
	return err
}

// Unmatch clears a file's match back to unmatched (owner undo), including a
// manual match.
func (s *Service) Unmatch(ctx context.Context, fileID int64) error {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return err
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
	if err := s.clearMatchTx(ctx, tx, f, root.LibraryID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if f.TitleKey != 0 {
		s.notifyMembershipChanged(root.LibraryID)
	}
	return s.refreshCounts(ctx, f.RootID)
}

// --- Personal items ---

// ListPersonal lists personal items for a library, folder by folder then
// by title. Wave 1's minimal list API: folder chain is returned whole so
// wave 2 can render the tree. The order lives on local_personal alone
// (local_personal_browse), so a page is an index walk of one page's rows
// at any library size; ordering by the file's relpath instead would sort
// every personal row to render page one.
func (s *Service) ListPersonal(ctx context.Context, libraryID core.LibraryID, limit, offset int) ([]PersonalItem, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	q := `SELECT f.id, f.root_id, p.library_id, p.parent_path, f.relpath, p.folder_chain, p.title, f.size, f.mtime, f.probe, COALESCE(pf.id, 0), f.mtime, f.key_volume, f.key_index,
		COALESCE(f.identity_mtime,f.mtime), COALESCE(f.identity_volume,f.key_volume), COALESCE(f.identity_index,f.key_index)
		FROM local_personal p
		JOIN local_files f ON f.id=p.file_id
		LEFT JOIN local_personal_folders pf ON pf.library_id=p.library_id AND pf.path=p.parent_path
		WHERE 1=1`
	var args []any
	if libraryID != 0 {
		q += ` AND p.library_id=?`
		args = append(args, int64(libraryID))
	}
	allowed, restricted := core.CatalogViewerAllowedLibraries(ctx)
	if restricted {
		if len(allowed) == 0 || (libraryID != 0 && !slices.Contains(allowed, libraryID)) {
			return nil, nil
		}
		if libraryID == 0 {
			q += ` AND p.library_id IN (` + personalPlaceholders(len(allowed)) + `)`
			for _, id := range allowed {
				args = append(args, int64(id))
			}
		}
	}
	if offset >= personalRankSpan || (libraryID == 0 && restricted) {
		return s.rankConsolePersonal(ctx, libraryID, allowed, limit, offset)
	}
	q += ` ORDER BY p.folder_chain, p.title, p.file_id LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	return queryPersonalItems(ctx, s.db, q, args...)
}
