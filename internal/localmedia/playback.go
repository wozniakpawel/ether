package localmedia

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
	"github.com/braedonsaunders/ether/internal/store"
)

// multiFileSource is a core.MediaSource over several files read as
// one byte stream: stacked parts (cd1/cd2) and disc-folder features
// play as one item in every frontend, concatenated at the stream
// layer. Byte concatenation is exact for MPEG-TS/PS parts and disc
// clips; for other containers playback of later parts depends on the demuxer.
type multiFileSource struct {
	files     []*os.File
	ends      []int64 // cumulative end offset per file
	size      int64
	name      string
	releaseID string

	mu               sync.Mutex
	failed           bool
	onFail           func()
	startupRootCheck func(context.Context) error
}

var (
	_ core.MediaSource     = (*multiFileSource)(nil)
	_ core.ContextReaderAt = (*multiFileSource)(nil)
)

func openMultiFileSource(paths []string, name, releaseID string, onFail func(), open func(string) (*os.File, error)) (*multiFileSource, error) {
	s := &multiFileSource{name: name, releaseID: releaseID, onFail: onFail}
	for _, p := range paths {
		f, err := open(p)
		if err != nil {
			_ = s.Close()
			return nil, core.ErrNotAvailable
		}
		fi, err := f.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			_ = f.Close()
			_ = s.Close()
			return nil, core.ErrNotAvailable
		}
		s.files = append(s.files, f)
		s.size += fi.Size()
		s.ends = append(s.ends, s.size)
	}
	if len(s.files) == 0 || s.size <= 0 {
		_ = s.Close()
		return nil, core.ErrNotAvailable
	}
	return s, nil
}

func (s *multiFileSource) noteFail() {
	s.mu.Lock()
	first := !s.failed
	s.failed = true
	cb := s.onFail
	s.mu.Unlock()
	if first && cb != nil {
		cb()
	}
}

func (s *multiFileSource) ReadAt(p []byte, off int64) (int, error) {
	return s.ReadAtContext(context.Background(), p, off)
}

func (s *multiFileSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
	if off < 0 {
		return 0, errors.New("localmedia: negative offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= s.size {
		return 0, io.EOF
	}
	idx := sort.Search(len(s.ends), func(i int) bool { return off < s.ends[i] })
	var total int
	for total < len(p) && idx < len(s.ends) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return total, err
			}
		}
		end := s.ends[idx]
		if off == end {
			idx++
			continue
		}
		var start int64
		if idx > 0 {
			start = s.ends[idx-1]
		}
		want := int(min(int64(len(p)-total), end-off))
		n, err := s.files[idx].ReadAt(p[total:total+want], off-start)
		total += n
		off += int64(n)
		if n != want || (err != nil && !errors.Is(err, io.EOF)) {
			s.noteFail()
			return total, fmt.Errorf("%w: local file read failed", core.ErrSourceUnavailable)
		}
	}
	if total < len(p) {
		return total, io.EOF
	}
	return total, nil
}

func (s *multiFileSource) Size() int64       { return s.size }
func (s *multiFileSource) Name() string      { return s.name }
func (s *multiFileSource) ReleaseID() string { return s.releaseID }
func (s *multiFileSource) Close() error      { return closeFiles(s.files) }

// closePatience is how long closing waits for the files. A close waits for the
// reads under way, and on a mount that hangs those may never return.
const closePatience = 100 * time.Millisecond

// closeFiles closes files. One that a hanging read keeps open is closed when
// the read returns; nobody waits for it.
func closeFiles[F io.Closer](files []F) error {
	closed := make(chan error, 1)
	go func() {
		var first error
		for _, f := range files {
			if err := f.Close(); err != nil && first == nil {
				first = err
			}
		}
		closed <- first
	}()
	patience := time.NewTimer(closePatience)
	defer patience.Stop()
	select {
	case err := <-closed:
		return err
	case <-patience.C:
		return nil
	}
}

// NoteFileUnreadable checks the root after a playback read or open failure.
// Only a root that cannot be listed, or has gone empty despite its indexed
// file, is taken offline until its next successful scan.
func (s *Service) NoteFileUnreadable(ctx context.Context, fileID int64) error {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return err
	}
	root, err := s.GetRoot(ctx, f.RootID)
	if err != nil {
		return err
	}
	return s.notePlaybackRootFailure(ctx, root)
}

func (s *Service) notePlaybackRootFailure(ctx context.Context, root Root) error {
	folder, err := os.Open(root.Path)
	if err == nil {
		entries, readErr := folder.Readdirnames(1)
		_ = folder.Close()
		if len(entries) > 0 && (readErr == nil || errors.Is(readErr, io.EOF)) {
			return nil
		}
	}
	_, err = s.applyRootStatus(ctx, root, RootStatus{Reason: "drive offline"}, false, 0)
	return err
}

func (s *Service) failHook(root Root, fileID int64) func() {
	return func() {
		ctx := context.Background()
		if err := s.notePlaybackRootFailure(ctx, root); err != nil {
			s.log.DebugContext(ctx, "could not mark local root offline", "file", fileID, "err", err)
		}
	}
}

// OpenSource opens a local file as a playback source: a single file
// (including .iso images, expanded downstream), stacked parts as
// one stream, or a disc folder's main feature. A read failure mid-
// play returns core.ErrSourceUnavailable so the playback manager can
// fail over. A root that is itself unavailable stops offering releases. .strm files are
// refused here: they are links, resolved at prepare time only.
func (s *Service) OpenSource(ctx context.Context, fileID int64, releaseID string) (core.MediaSource, error) {
	return s.openSource(ctx, fileID, "", releaseID)
}

func (s *Service) openSource(ctx context.Context, fileID int64, guid, releaseID string) (core.MediaSource, error) {
	full, root, f, err := s.playbackFilePath(ctx, fileID)
	if err != nil {
		return nil, err
	}
	if deferArrOpen(ctx, f) {
		return nil, core.ErrForegroundOnly
	}
	stack, err := s.stackManifest(ctx, fileID)
	if err != nil {
		return nil, core.ErrNotAvailable
	}
	if guid != "" || strings.HasPrefix(releaseID, "local:") {
		if err := s.validateRelease(ctx, f, stack, guid, releaseID); err != nil {
			return nil, err
		}
	}
	if f.Kind == KindStrm || f.Unreadable || f.MatchState == StateIgnored {
		return nil, core.ErrNotAvailable
	}
	checkRoot := func(ctx context.Context) error {
		if root.Network {
			return nil
		}
		checkCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		current, err := s.GetRoot(checkCtx, root.ID)
		if errors.Is(err, ErrNotFound) || err == nil && (!current.Online || current.generation != root.generation) {
			return ErrRootOffline
		}
		return nil
	}
	return core.RunLocalStartupIO(ctx, func() error { return checkRoot(ctx) }, func(src core.MediaSource) {
		_ = src.Close()
	}, func() (core.MediaSource, error) {
		src, err := s.openPlaybackFiles(ctx, full, root, f, stack, releaseID)
		switch src := src.(type) {
		case *multiFileSource:
			if src != nil {
				src.startupRootCheck = checkRoot
			}
		case *singleFileSource:
			src.startupRootCheck = checkRoot
		}
		return src, err
	})
}

func (s *multiFileSource) ReadLocalStartup(ctx context.Context) error {
	if s.startupRootCheck == nil {
		return nil
	}
	_, err := core.RunLocalStartupIO(ctx, func() error { return s.startupRootCheck(ctx) }, nil, func() (struct{}, error) {
		return struct{}{}, core.ReadLocalStartupByte(s)
	})
	if errors.Is(err, ErrRootOffline) {
		return core.ErrLocalRootOffline
	}
	return err
}

func (s *Service) openPlaybackFiles(ctx context.Context, full string, root Root, f File, stack stackManifest, releaseID string) (core.MediaSource, error) {
	hook := s.failHook(root, f.ID)
	open := s.fileOpener(ctx, root)
	if len(stack.members) > 0 {
		return stack.open(root.Path, path.Base(f.RelPath), releaseID, hook, open)
	}
	if f.Kind == KindDisc && isDiscFolderPath(full, open) {
		files, name, err := discFeatureFiles(full, open)
		if err != nil {
			hook()
			return nil, err
		}
		return openMultiFileSource(files, name, releaseID, hook, open)
	}
	file, err := open(full)
	if err != nil {
		hook()
		return nil, openError{err}
	}
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = file.Close()
		hook()
		return nil, core.ErrNotAvailable
	}
	return &singleFileSource{multiFileSource: multiFileSource{
		files: []*os.File{file}, ends: []int64{fi.Size()}, size: fi.Size(),
		name: path.Base(f.RelPath), releaseID: releaseID, onFail: hook,
	}, file: file, path: full}, nil
}

// openError is a library file that did not open. Its text stays the plain
// core.ErrNotAvailable, because the cause names the file's path. OpenFailure
// says why.
type openError struct{ cause error }

func (openError) Error() string     { return core.ErrNotAvailable.Error() }
func (e openError) Unwrap() []error { return []error{core.ErrNotAvailable, e.cause} }

// OpenFailure names why a library file could not be opened, without its path.
// It is empty when the error does not tell.
func OpenFailure(err error) string {
	for _, cause := range []error{scan.ErrLinkOutside, fs.ErrPermission, fs.ErrNotExist} {
		if errors.Is(err, cause) {
			return cause.Error()
		}
	}
	return ""
}

func (m stackManifest) open(rootPath, name, releaseID string, hook func(), open func(string) (*os.File, error)) (*multiFileSource, error) {
	source := &multiFileSource{name: name, releaseID: releaseID, size: m.size, onFail: hook}
	for _, member := range m.members {
		file, err := open(filepath.Join(rootPath, filepath.FromSlash(member.diskPath)))
		if err != nil {
			_ = source.Close()
			return nil, openError{err}
		}
		source.files = append(source.files, file)
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() != member.version.Size {
			_ = source.Close()
			return nil, core.ErrNotAvailable
		}
		if !member.version.Key.IsZero() {
			dev, ino, _ := core.OpenFileID(file, info)
			current := scan.FileVersion{Size: info.Size(), ModTime: info.ModTime(), Key: scan.FileKey{Volume: dev, Index: ino}}
			if member.version.Changed(current) {
				_ = source.Close()
				return nil, core.ErrNotAvailable
			}
		}
		source.ends = append(source.ends, member.end)
	}
	return source, nil
}

// singleFileSource also satisfies core.LocalFileSource, which the
// session layer uses for change detection and direct file inputs.
type singleFileSource struct {
	multiFileSource
	file *os.File
	path string
}

var (
	_ core.LocalFileSource = (*singleFileSource)(nil)
	_ core.ContextReaderAt = (*singleFileSource)(nil)
)

func (s *singleFileSource) LocalFile() *os.File   { return s.file }
func (s *singleFileSource) LocalFilePath() string { return s.path }

// OpenSourceGUID opens a current local-file playback selection.
func (s *Service) OpenSourceGUID(ctx context.Context, guid, releaseID string) (core.MediaSource, error) {
	id, ok := ParseGUID(guid)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return s.openSource(ctx, id, guid, releaseID)
}

// External subtitle formats Ether can serve as timed text. Image-
// based sidecars (.sup, .idx/.sub) are not offered as external text
// tracks.
var textSidecarExts = map[string]string{
	".srt": "srt", ".vtt": "webvtt", ".ass": "ass", ".ssa": "ssa", ".sub": "sub",
}

// SidecarRefPrefix namespaces native local-file sidecar subtitle
// ids inside the subtitle service's ExternalURL space:
// "ether-subtitle:localfile-<file id>-<sidecar id>".
const SidecarRefPrefix = "localfile-"

// SidecarRef builds the subtitle-service id for one stored sidecar.
func SidecarRef(fileID int64, id int) string {
	return fmt.Sprintf("%s%d-%d", SidecarRefPrefix, fileID, id)
}

// ParseSidecarRef reads a SidecarRef back.
func ParseSidecarRef(ref string) (fileID int64, id int, ok bool) {
	rest, cut := strings.CutPrefix(ref, SidecarRefPrefix)
	if !cut {
		return 0, 0, false
	}
	file, slot, found := strings.Cut(rest, "-")
	fileID, fileErr := strconv.ParseInt(file, 10, 64)
	id, idErr := strconv.Atoi(slot)
	return fileID, id, found && fileErr == nil && idErr == nil && fileID > 0 && id >= 0
}

// SidecarStreams returns a file's stored text sidecars as external
// subtitle streams (spec item 7), with language and forced/SDH
// flags, in the same shape provider sidecars take.
func (s *Service) SidecarStreams(ctx context.Context, fileID int64) ([]core.StreamInfo, error) {
	if page, ok := ctx.Value(releasePageKey{}).(releasePage); ok && page.service == s {
		if tracks, found := page.sidecars[fileID]; found {
			return tracks, page.sidecarErr
		}
	}
	out := make(map[int64][]core.StreamInfo, 1)
	err := s.readSidecarStreams(ctx, []int64{fileID}, out)
	return out[fileID], err
}

// SidecarStreamsMany reads the stored tracks for a set of selected files.
func (s *Service) SidecarStreamsMany(ctx context.Context, fileIDs []int64) (map[int64][]core.StreamInfo, error) {
	out := make(map[int64][]core.StreamInfo, len(fileIDs))
	var missing []int64
	page, havePage := ctx.Value(releasePageKey{}).(releasePage)
	for _, id := range fileIDs {
		if _, known := out[id]; known {
			continue
		}
		out[id] = nil
		if tracks, found := page.sidecars[id]; havePage && page.service == s && found && page.sidecarErr == nil {
			out[id] = tracks
		} else {
			missing = append(missing, id)
		}
	}
	err := s.readSidecarStreams(ctx, missing, out)
	return out, err
}

func (s *Service) readSidecarStreams(ctx context.Context, ids []int64, out map[int64][]core.StreamInfo) error {
	if len(ids) == 0 {
		return nil
	}
	encoded, _ := json.Marshal(ids)
	keys := `SELECT value FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		keys = `SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))`
	}
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), `SELECT sc.file_id, sc.relpath, sc.language, sc.forced, sc.sdh, sc.is_default, i.sidecar_id
		FROM local_sidecars sc JOIN local_sidecar_ids i ON i.file_id=sc.file_id AND i.relpath=sc.relpath
		WHERE sc.file_id IN (`+keys+`) ORDER BY sc.file_id, sc.relpath`, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sc Sidecar
		var fileID int64
		var forced, sdh, def, id int
		if err := rows.Scan(&fileID, &sc.RelPath, &sc.Language, &forced, &sdh, &def, &id); err != nil {
			return err
		}
		sc.Forced, sc.SDH, sc.Default = forced != 0, sdh != 0, def != 0
		if stream, ok := textSidecarStream(fileID, id, sc); ok {
			out[fileID] = append(out[fileID], stream)
		}
	}
	return rows.Err()
}

func textSidecarStream(fileID int64, id int, sc Sidecar) (core.StreamInfo, bool) {
	codec, ok := textSidecarExts[strings.ToLower(path.Ext(sc.RelPath))]
	if !ok {
		return core.StreamInfo{}, false
	}
	st := core.StreamInfo{
		Type: "subtitle", Codec: codec, Language: sc.Language,
		Title: path.Base(sc.RelPath), Forced: sc.Forced, Default: sc.Default,
		External: true, ExternalURL: "ether-subtitle:" + SidecarRef(fileID, id),
		ProviderTitle: "Local files",
	}
	if sc.SDH {
		hi := true
		st.HearingImpaired = &hi
	}
	st.InferSubtitleHearingImpaired()
	return st, true
}

// OpenSidecar opens one offered sidecar by its stable id.
func (s *Service) OpenSidecar(ctx context.Context, fileID int64, id int) ([]byte, string, error) {
	raw, codec, _, err := s.OpenSidecarWithLanguage(ctx, fileID, id)
	return raw, codec, err
}

// OpenSidecarWithLanguage also returns the recorded language for text decoding.
func (s *Service) OpenSidecarWithLanguage(ctx context.Context, fileID int64, id int) ([]byte, string, string, error) {
	var sc Sidecar
	err := s.db.QueryRowContext(ctx, `SELECT sc.relpath, sc.language
		FROM local_sidecar_ids i JOIN local_sidecars sc ON sc.file_id=i.file_id AND sc.relpath=i.relpath
		WHERE i.file_id=? AND i.sidecar_id=?`, fileID, id).Scan(&sc.RelPath, &sc.Language)
	if err == sql.ErrNoRows {
		return nil, "", "", core.ErrNotFound
	}
	if err != nil {
		return nil, "", "", err
	}
	codec, ok := textSidecarExts[strings.ToLower(path.Ext(sc.RelPath))]
	if !ok {
		return nil, "", "", core.ErrNotFound
	}
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return nil, "", "", err
	}
	root, err := s.GetRoot(ctx, f.RootID)
	if err != nil {
		return nil, "", "", err
	}
	if !root.Online || !f.MissingSince.IsZero() {
		return nil, "", "", ErrRootOffline
	}
	full := filepath.Join(root.Path, filepath.FromSlash(sc.RelPath))
	file, err := s.fileOpener(ctx, root)(full)
	if err != nil {
		return nil, "", "", core.ErrNotAvailable
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, "", "", core.ErrNotAvailable
	}
	return data, codec, sc.Language, nil
}

// TitleSidecarStreams returns the external subtitle streams of
// every matched local file for one title (movie: season<0), for the
// frontend sidecar catalog. Indexed reads only.
func (s *Service) TitleSidecarStreams(ctx context.Context, id TitleIdentity, season, episode int) ([]core.StreamInfo, error) {
	rels, err := s.LocalReleases(ctx, id, season, episode)
	if err != nil {
		return nil, err
	}
	var out []core.StreamInfo
	for _, rel := range rels {
		fileID, ok := ParseGUID(rel.GUID)
		if !ok {
			continue
		}
		streams, err := s.SidecarStreams(ctx, fileID)
		if err != nil {
			return nil, err
		}
		out = append(out, streams...)
	}
	return out, nil
}

// NextEpisodeFile returns the matched local file for the episode
// right after a file's last episode in the same season, for lazy
// next-episode preparation while the current episode plays.
func (s *Service) NextEpisodeFile(ctx context.Context, fileID int64) (File, bool, error) {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return File{}, false, err
	}
	if f.MatchKind != "episode" || len(f.Episodes) == 0 {
		return File{}, false, nil
	}
	last := f.Episodes[len(f.Episodes)-1]
	id := TitleIdentity{Key: f.TitleKey, TMDB: f.TMDB, IMDB: f.IMDB, TVDB: f.TVDB, AniDB: f.AniDB}
	rels, err := s.LocalReleases(ctx, id, last.Season, last.Episode+1)
	if err != nil || len(rels) == 0 {
		return File{}, false, err
	}
	nextID, ok := ParseGUID(rels[0].GUID)
	if !ok {
		return File{}, false, nil
	}
	next, err := s.GetFile(ctx, nextID)
	return next, err == nil, err
}
