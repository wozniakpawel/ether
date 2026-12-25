package localmedia

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/encguard"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
	"github.com/braedonsaunders/ether/internal/store"
)

// This file wires the wave-1 scan engine and identifier into the store:
//
//	scan.Scanner --State--> Service.ScanState* reads (per directory)
//	scan.Scanner --Sink-->  Service.ApplyChanges / UpsertDirs / ApplyRootStatus
//	Runner, after each scan: filesNeedingIdentify
//	  -> identify.Identify -> Service.ApplyProposals -> Materialize
//
// Scans run when a root is added, on filesystem events (local disks),
// on a five-minute poll (network roots and watch fallbacks), when the
// app starts (to catch changes made while it was down), and on the
// owner's Rescan. Nothing here runs on a client request path.

// MatchedTitle is one catalogue title a scan just matched files to.
// Season is -1 for movies; for episodes it names the season the files
// carry, so the materialiser can fetch that season's episodes too.
type MatchedTitle struct {
	TMDB   int64
	Kind   string // "movie" or "episode"
	Season int
}

// RunnerOptions carries the app-level pieces the wiring needs. Every
// field may be nil; a nil Searcher simply sends parse-only files to
// Needs a look, and a nil ArrForRoot means every file takes the full
// matching path.
type RunnerOptions struct {
	Searcher                  identify.Searcher
	EpisodeChecker            identify.EpisodeChecker
	BeginIdentify             func(context.Context) context.Context
	AbsoluteMapper            func(ids identify.IDs, absolute int) (season, episode int, ok bool)
	ResolveEpisodeCoordinates func(context.Context, identify.IDs, []int, string) []EpisodeRef
	// ArrForRoot returns Arr-asserted identities keyed by path
	// relative to the root, for the files an Arr manages. Best
	// effort: an error is logged and matching falls back to Ether.
	ArrForRoot func(ctx context.Context, root Root) (map[string]identify.ArrInfo, error)
	// ArrForScan also reports links rejected while mapping current Arr files.
	ArrScanIndex    func(ctx context.Context, root Root, skipLink func(rel, target string, err error), writer ArrScanWriter) error
	ArrScanRevision func(context.Context, Root) (ArrRevision, error)
	ArrMedia        func([]byte, bool) (identify.ArrInfo, error)
	ArrForScan      func(ctx context.Context, root Root, skipLink func(rel, target string, err error)) (map[string]identify.ArrInfo, error)
	ArrManagesRoot  func(context.Context, Root) bool
	// QuietTime reports the hours for work that reads whole folders. Nil
	// means any time.
	QuietTime func() bool
	// ArrForPreview can restrict filesystem lookups to the sampled files.
	ArrForPreview func(ctx context.Context, root Root, entries []Entry) (map[string]identify.ArrInfo, error)
	// ResolveNFO supplies a catalogue ID for a match whose NFO only
	// supplied external provider IDs.
	ResolveNFO func(ctx context.Context, ids identify.IDs, kind string) int64
	// Materialize observes pending titles. An observer cannot acknowledge work.
	Materialize func(ctx context.Context, titles []MatchedTitle)
	// MaterializeCommitted fetches catalogue records in the scan job and
	// returns only the titles whose required records were stored.
	MaterializeCommitted func(ctx context.Context, titles []MatchedTitle) []MatchedTitle
	// ExpectedRuntime returns a catalogue runtime for the proposed movie or
	// combined episode set. Zero leaves the match unchanged.
	ExpectedRuntime func(context.Context, Proposal) time.Duration
	// Gate pauses scanning while a device is busy (playback).
	Gate scan.Gate
	// ProbeFile runs ffprobe under a per-device concurrency bound at import
	// on local disks and on use for network or virtual mounts. Nil keeps
	// file-name facts. .strm files are never passed to it.
	ProbeFile func(ctx context.Context, absPath string) (Probe, error)
	// ProbeLimit bounds concurrent probes per device (default: 1
	// for network roots, 2 otherwise). Probing also waits behind
	// the Gate, like scanning.
	ProbeLimit func(root Root) int
	// AfterProbe runs in the scan job right after a probe is stored
	// (sidecar sync, for example). Errors are the caller's to log.
	AfterProbe func(ctx context.Context, root Root, file File, probe Probe)
	// OnScanFinished runs in the scan job after an online scan finishes
	// (for example, completing one-time arr-file release migrations once
	// the new local files are stored). Never runs on a client path.
	OnScanFinished func(ctx context.Context, root Root)
	// OnPlayed runs off the play path when a local file is actually
	// played (marker warming in the app). Lazy-analysis only: it
	// must not sweep the library.
	OnPlayed func(ctx context.Context, file File, episode core.EpisodeNumber)
	Logger   *slog.Logger
	// PollInterval is the network-root check cadence (default 5m).
	PollInterval time.Duration
	// SettleAge overrides the scanner's still-copying quiet period.
	SettleAge time.Duration
	// Clock supplies the scanner time for file settling.
	Clock func() time.Time
}

const (
	defaultPollInterval = 5 * time.Minute
	hostSharedInterval  = time.Hour
	maxNFOBytes         = 1 << 20
	identifyBatch       = 500
)

// Runner is the local-files scan and match engine. It implements the
// Scanner and Identifier interfaces the owner API takes.
type Runner struct {
	svc     *Service
	opts    RunnerOptions
	log     *slog.Logger
	scanner *scan.Scanner
	// hostShared is scan.HostShared.
	hostShared func(path string) (bool, error)

	mu           sync.Mutex
	roots        map[int64]*rootLifecycle
	probes       map[int64]*scanRunState
	walkFailed   map[int64]time.Time // daily walks that ended with an error
	probeMu      sync.Mutex
	probeCh      map[string]chan struct{} // per-device probe bounds
	detailProbes sync.Map                 // file ID to in-flight detail job
	opens        flight.Group[int64, struct{}]
	baseCtx      context.Context
	cancel       context.CancelFunc
	started      bool
	closed       bool
	wg           sync.WaitGroup
}

var (
	_ Scanner    = (*Runner)(nil)
	_ Identifier = (*Runner)(nil)
)

type rootLifecycle struct {
	mu            sync.Mutex // serializes scans and observer replacement
	binding       Root
	run           *scanRunState
	queued        int // background scans awaiting or holding this lifecycle, guarded by Runner.mu
	observer      *scan.Watcher
	arrCheckpoint *arrScanIndex // protected by mu
	arrRevision   ArrRevision
	libraryID     core.LibraryID                       // protected by Runner.mu
	activeScans   map[*scanRunState]context.CancelFunc // protected by Runner.mu
}

type scanRunState struct {
	binding          Root
	epoch            int64
	verifiedDevice   string
	verifiedNetwork  bool
	deferMediaProbe  bool
	arrManagesRoot   bool
	fullWalk         bool // of an Arr's folder: also what the Arr doesn't list
	oneFolder        bool // an import, or somebody's look at one folder
	rest             *scan.Rest
	yieldFrom        time.Time // a scan that makes room works before that as long as it took to begin
	ownFiles         bool      // files that the Arr dropped and that Ether reads itself now
	explicitIdentify bool
	progress         ScanProgress // guarded by Runner.mu
	ctx              context.Context
	rootID           int64
	probeDone        chan struct{}
	dirs             []DirFingerprint
	changedDirs      map[string]bool
	nfoDirs          map[string]bool
	newProbeFailures map[int64]bool // failed during pre-match review on an explicit rescan
	arr              map[string]identify.ArrInfo
	indexed          map[string]scan.IndexedFile
	arrIndex         *arrScanIndex
}

// ScanProgress reports active work without consulting the store.
func (r *Runner) ScanProgress(rootID int64) *ScanProgress {
	r.mu.Lock()
	defer r.mu.Unlock()
	var run *scanRunState
	life := r.roots[rootID]
	if life != nil {
		run = life.run
	}
	if run == nil {
		run = r.probes[rootID]
	}
	if run != nil {
		progress := run.progress
		return &progress
	}
	if life != nil && life.queued > 0 {
		return &ScanProgress{Phase: "walking"}
	}
	return nil
}

func (r *Runner) setScanProgress(run *scanRunState, phase string, done, total int) {
	r.mu.Lock()
	run.progress = ScanProgress{Phase: phase, Done: done, Total: total}
	r.mu.Unlock()
}

func NewRunner(svc *Service, opts RunnerOptions) *Runner {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runner{
		svc: svc, opts: opts, log: log.With("component", "localmedia-runner"), hostShared: scan.HostShared,
		roots: map[int64]*rootLifecycle{}, probes: map[int64]*scanRunState{}, walkFailed: map[int64]time.Time{}, baseCtx: ctx, cancel: cancel,
	}
	r.scanner = &scan.Scanner{
		State: scanStateAdapter{r: r}, Sink: scanSinkAdapter{r: r},
		Gate: opts.Gate, SettleAge: opts.SettleAge, Clock: opts.Clock,
		RegisteredPaths: func(ctx context.Context) []string {
			roots, err := svc.ListRoots(ctx, 0)
			if err != nil {
				return nil
			}
			paths := make([]string, 0, len(roots))
			for _, root := range roots {
				paths = append(paths, root.Path)
			}
			return paths
		},
		LinkPaths: func(ctx context.Context, root scan.Root) scan.LinkPaths {
			id, err := parseRootID(root.ID)
			if err != nil {
				return scan.LinkPaths{}
			}
			stored, err := svc.GetRoot(ctx, id)
			if err != nil || stored.Path != root.Path {
				return scan.LinkPaths{}
			}
			return svc.RootLinkPaths(ctx, stored)
		},
		IndexedOnly: func(ctx context.Context) bool {
			run, _ := ctx.Value(scanEpochKey{}).(*scanRunState)
			return run != nil && run.arrManagesRoot && !run.fullWalk
		},
		Managed: func(ctx context.Context) bool {
			run, _ := ctx.Value(scanEpochKey{}).(*scanRunState)
			return run != nil && run.fullWalk && run.arrIndex != nil
		},
		Yield: func(ctx context.Context) bool {
			run, _ := ctx.Value(scanEpochKey{}).(*scanRunState)
			return run != nil && !run.oneFolder && svc.rootScanLock(run.rootID).urgent.Load() > 0 && time.Now().After(run.yieldFrom)
		},
		Resume: func(ctx context.Context) *scan.Rest {
			if run, _ := ctx.Value(scanEpochKey{}).(*scanRunState); run != nil {
				return run.rest
			}
			return nil
		},
		IndexedSource: func(ctx context.Context) scan.IndexedSource {
			if run, _ := ctx.Value(scanEpochKey{}).(*scanRunState); run != nil && run.arrIndex != nil {
				return run.arrIndex
			}
			return nil
		},
		IndexedFiles: func(ctx context.Context, _ scan.Root) map[string]scan.IndexedFile {
			if run, _ := ctx.Value(scanEpochKey{}).(*scanRunState); run != nil {
				return run.indexed
			}
			return nil
		},
	}
	return r
}

// --- type bridges (field-for-field by design) ---

func scanEntryToLocal(e scan.Entry) Entry {
	return Entry{
		RootID: e.RootID, RelPath: e.RelPath, Size: e.Size, ModTime: e.ModTime,
		Key: FileKey{Volume: e.Key.Volume, Index: e.Key.Index}, Kind: Kind(e.Kind),
		DiskRelPath: e.DiskRelPath, verifiedRootVolume: e.VerifiedRootVolume, contentSample: e.ContentSample,
		Unreadable: e.Unreadable, indexed: e.IndexedFile,
	}
}

func localEntryToScan(e Entry) scan.Entry {
	return scan.Entry{
		RootID: e.RootID, RelPath: e.RelPath, Size: e.Size, ModTime: e.ModTime,
		Key: scan.FileKey{Volume: e.Key.Volume, Index: e.Key.Index}, Kind: scan.Kind(e.Kind),
		DiskRelPath: e.DiskRelPath, ContentSample: e.contentSample, Unreadable: e.Unreadable, IndexedFile: e.indexed,
	}
}

func localEntryToIdentify(e Entry) identify.Entry {
	return identify.Entry{RelPath: e.RelPath, Size: e.Size, Kind: identify.Kind(e.Kind), ModTime: e.ModTime}
}

func identifyProposalToLocal(p identify.Proposal) Proposal {
	out := Proposal{
		RelPath: p.RelPath, Kind: p.Kind, Confidence: p.Confidence, Source: p.Source,
		Season: p.Season, Episodes: p.Episodes, Absolute: p.Absolute, AirDate: p.AirDate,
		Edition: p.Edition, VersionGroup: p.VersionGroup,
		ExtraType: p.ExtraType, ExtraOf: p.ExtraOf, Parts: p.Parts, PersonalPath: p.PersonalPath,
		NeedsLook: p.NeedsLook, arrEvidence: p.ArrEvidence,
		matchEvidence: p.MatchEvidence, companionsOnly: p.CompanionsOnly, retryMatch: p.RetryMatch,
	}
	for _, c := range p.Candidates {
		kind := c.Kind
		if kind == "tv" {
			kind = "episode"
		}
		out.Candidates = append(out.Candidates, Candidate{
			TMDB: c.IDs.TMDB, IMDB: c.IDs.IMDB, TVDB: c.IDs.TVDB, AniDB: c.IDs.AniDB,
			Title: c.Title, Year: c.Year, Kind: kind, Score: c.Score,
		})
	}
	for _, sc := range p.Sidecars {
		out.Sidecars = append(out.Sidecars, Sidecar{RelPath: sc.RelPath, Language: sc.Language,
			Forced: sc.Forced, SDH: sc.SDH, Default: sc.Default})
	}
	return out
}

func scanStatusToLocal(st scan.RootStatus) RootStatus {
	return RootStatus{
		RootID: st.RootID, Online: st.Online, Reason: st.Reason, Device: st.Device,
		PreviousDevice: st.PreviousDevice,
		FileKeyVolume:  st.FileKeyVolume, SameStorage: st.SameStorage,
		Network: st.Network, DirTimesUnreliable: st.DirTimesUnreliable,
		Watching: st.Watching, Polling: st.Polling,
	}
}

// --- scanner State, backed by the Service ---

type scanStateAdapter struct{ r *Runner }

func (a scanStateAdapter) ctx(rootID string) (context.Context, int64, error) {
	return a.r.runCtx(rootID)
}

func (a scanStateAdapter) Dir(rootID, rel string) (scan.DirFingerprint, bool, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return scan.DirFingerprint{}, false, err
	}
	fp, ok, err := a.r.svc.ScanStateDir(ctx, id, rel)
	if err != nil || !ok {
		return scan.DirFingerprint{}, ok, err
	}
	return scan.DirFingerprint{ModTime: fp.ModTime, EntryCount: int(fp.EntryCount), NamesHash: fp.NamesHash, DiskRel: fp.DiskRelPath}, true, nil
}

func (a scanStateAdapter) Files(rootID, dirRel string) ([]scan.Entry, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return nil, err
	}
	files, err := a.r.svc.ScanStateFiles(ctx, id, dirRel)
	if err != nil {
		return nil, err
	}
	out := make([]scan.Entry, len(files))
	for i, f := range files {
		out[i] = localEntryToScan(f)
	}
	return out, nil
}

func (a scanStateAdapter) FileByKey(rootID string, key scan.FileKey) (scan.Entry, bool, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return scan.Entry{}, false, err
	}
	rows, err := a.r.svc.db.QueryContext(ctx, `SELECT relpath, disk_relpath, kind, size, content_sample FROM local_files
		WHERE root_id=? AND (key_volume<>0 OR key_index<>0) AND key_volume=? AND key_index=? LIMIT 2`,
		id, int64(key.Volume), int64(key.Index))
	if err != nil {
		return scan.Entry{}, false, err
	}
	defer func() { _ = rows.Close() }()
	e := scan.Entry{RootID: rootID, Key: key}
	if !rows.Next() {
		return scan.Entry{}, false, rows.Err()
	}
	if err := rows.Scan(&e.RelPath, &e.DiskRelPath, &e.Kind, &e.Size, &e.ContentSample); err != nil {
		return scan.Entry{}, false, err
	}
	return e, !rows.Next(), rows.Err()
}

func (a scanStateAdapter) FileByIndexKey(rootID, key string) (scan.Entry, bool, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return scan.Entry{}, false, err
	}
	rows, err := a.r.svc.db.QueryContext(ctx, `SELECT relpath, disk_relpath, key_volume, kind
		FROM local_files WHERE root_id=? AND arr_file_key=? AND arr_file_key<>'' LIMIT 2`, id, key)
	if err != nil {
		return scan.Entry{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return scan.Entry{}, false, rows.Err()
	}
	e := scan.Entry{RootID: rootID}
	var volume int64
	if err := rows.Scan(&e.RelPath, &e.DiskRelPath, &volume, &e.Kind); err != nil {
		return scan.Entry{}, false, err
	}
	e.Key.Volume = uint64(volume) //nolint:gosec // stored bit pattern
	return e, !rows.Next(), rows.Err()
}

func (a scanStateAdapter) FileByIndexPath(rootID, rel string) (scan.Entry, bool, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return scan.Entry{}, false, err
	}
	e := scan.Entry{RootID: rootID, RelPath: rel}
	var volume int64
	err = a.r.svc.db.QueryRowContext(ctx, `SELECT disk_relpath, key_volume, kind FROM local_files WHERE root_id=? AND relpath=?`,
		id, rel).Scan(&e.DiskRelPath, &volume, &e.Kind)
	if errors.Is(err, sql.ErrNoRows) {
		return scan.Entry{}, false, nil
	}
	e.Key.Volume = uint64(volume) //nolint:gosec // stored bit pattern
	return e, err == nil, err
}

// IndexedDirectories includes directories with files that the current Arr
// snapshot no longer lists. They must go through the ordinary listing once.
func (a scanStateAdapter) IndexedDirectories(rootID string) ([]string, error) {
	return a.arrDirectories(rootID, "")
}

func (a scanStateAdapter) HeldDirectories(rootID string) ([]string, error) {
	return a.arrDirectories(rootID, ` AND unreadable<>0 AND missing_since=0`)
}

func (a scanStateAdapter) arrDirectories(rootID, where string) ([]string, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return nil, err
	}
	rows, err := a.r.svc.db.QueryContext(ctx, `SELECT DISTINCT dir FROM local_files WHERE root_id=? AND arr_revision<>''`+where, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var dirs []string
	for rows.Next() {
		var dir string
		if err := rows.Scan(&dir); err != nil {
			return nil, err
		}
		dirs = append(dirs, dir)
	}
	return dirs, rows.Err()
}

func scanKeyOrder(db *sql.DB, column string) string {
	if store.DialectOf(db) == store.Postgres {
		return column + ` COLLATE "C"`
	}
	return column
}

func (a scanStateAdapter) NextIndexedDirectory(rootID, after string) (string, bool, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return "", false, err
	}
	order := scanKeyOrder(a.r.svc.db, "dir")
	var dir string
	err = a.r.svc.db.QueryRowContext(ctx, `SELECT dir FROM local_files WHERE root_id=? AND `+order+`>? AND arr_revision<>''
		ORDER BY `+order+` LIMIT 1`, id, after).Scan(&dir)
	return dir, err == nil, ignoreNoRows(err)
}

func (a scanStateAdapter) IndexedFilePage(rootID, dir, after string, limit int) ([]scan.Entry, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return nil, err
	}
	order := scanKeyOrder(a.r.svc.db, "relpath")
	rows, err := a.r.svc.db.QueryContext(ctx, `SELECT relpath,disk_relpath,size,mtime,key_volume,key_index,kind,unreadable,content_sample,arr_file_key,arr_revision
		FROM local_files WHERE root_id=? AND dir=? AND missing_since=0 AND `+order+`>? ORDER BY `+order+` LIMIT ?`, id, dir, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []scan.Entry // Nearly all folders hold far fewer files than limit.
	for rows.Next() {
		e := scan.Entry{RootID: rootID}
		var mtime, volume, index int64
		var unreadable int
		if err := rows.Scan(&e.RelPath, &e.DiskRelPath, &e.Size, &mtime, &volume, &index, &e.Kind, &unreadable, &e.ContentSample, &e.IndexKey, &e.IndexRevision); err != nil {
			return nil, err
		}
		e.ModTime, e.Unreadable = nanoOrZero(mtime), unreadable != 0
		e.Key = scan.FileKey{Volume: uint64(volume), Index: uint64(index)} // stored bit patterns
		page = append(page, e)
	}
	return page, rows.Err()
}

// SampledFilesBySize uses the content index to find candidate old paths
// without opening any of the files in the new listing.
func (a scanStateAdapter) SampledFilesBySize(entry scan.Entry) ([]scan.Entry, error) {
	ctx, id, err := a.ctx(entry.RootID)
	if err != nil {
		return nil, err
	}
	rows, err := a.r.svc.db.QueryContext(ctx, `SELECT relpath, disk_relpath, key_volume, key_index FROM local_files
		WHERE root_id=? AND kind=? AND size=? AND content_sample<>''`, id, entry.Kind, entry.Size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []scan.Entry
	for rows.Next() {
		var old scan.Entry
		var volume, index int64
		if err := rows.Scan(&old.RelPath, &old.DiskRelPath, &volume, &index); err != nil {
			return nil, err
		}
		old.Key = scan.FileKey{Volume: uint64(volume), Index: uint64(index)} //nolint:gosec // stored bit pattern
		files = append(files, old)
	}
	return files, rows.Err()
}

// FileByContent considers only a unique prior recording in the same root.
func (a scanStateAdapter) FileByContent(entry scan.Entry) (scan.Entry, bool, error) {
	ctx, id, err := a.ctx(entry.RootID)
	if err != nil {
		return scan.Entry{}, false, err
	}
	rows, err := a.r.svc.db.QueryContext(ctx, `SELECT relpath, disk_relpath, key_volume FROM local_files
		WHERE root_id=? AND kind=? AND size=? AND content_sample=? AND content_sample<>'' LIMIT 2`,
		id, entry.Kind, entry.Size, entry.ContentSample)
	if err != nil {
		return scan.Entry{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return scan.Entry{}, false, rows.Err()
	}
	old := entry
	var volume int64
	if err := rows.Scan(&old.RelPath, &old.DiskRelPath, &volume); err != nil {
		return scan.Entry{}, false, err
	}
	old.Key.Volume = uint64(volume) //nolint:gosec // stored bit pattern
	return old, !rows.Next(), rows.Err()
}

// RecentCopy finds a unique indexed copy from the preceding scan. An older
// duplicate or a separately matched-by-owner copy keeps its own identity.
func (a scanStateAdapter) RecentCopy(source scan.Entry) (scan.Entry, bool, error) {
	ctx, id, err := a.ctx(source.RootID)
	if err != nil {
		return scan.Entry{}, false, err
	}
	run, _ := ctx.Value(scanEpochKey{}).(*scanRunState)
	if run == nil || run.binding.LastScanStarted.IsZero() {
		return scan.Entry{}, false, nil
	}
	rows, err := a.r.svc.db.QueryContext(ctx, `SELECT dest.relpath, dest.disk_relpath, dest.mtime,
		dest.key_volume, dest.key_index, dest.created_at, dest.manual, dest.id, src.id
		FROM local_files src JOIN local_files dest ON dest.root_id=src.root_id AND dest.kind=src.kind
			AND dest.size=src.size AND dest.id<>src.id
		WHERE src.root_id=? AND src.relpath=? AND src.content_sample=? AND dest.missing_since=0 AND dest.arr_revision=''
			AND (dest.content_sample=src.content_sample OR (dest.content_sample='' AND dest.created_at>=?)) LIMIT 2`,
		id, source.RelPath, source.ContentSample, run.binding.LastScanStarted.Unix())
	if err != nil {
		return scan.Entry{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return scan.Entry{}, false, rows.Err()
	}
	dest := source
	var mtime, volume, index, created, manual, destID, srcID int64
	if err := rows.Scan(&dest.RelPath, &dest.DiskRelPath, &mtime, &volume, &index, &created, &manual, &destID, &srcID); err != nil {
		return scan.Entry{}, false, err
	}
	dest.ModTime = nanoOrZero(mtime)
	dest.Key = scan.FileKey{Volume: uint64(volume), Index: uint64(index)} //nolint:gosec // stored bit pattern
	dest.VerifiedRootVolume = false
	return dest, !rows.Next() && manual == 0 && destID > srcID && created >= run.binding.LastScanStarted.Unix(), rows.Err()
}

func (a scanStateAdapter) Dirs(rootID, parentRel string) ([]string, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return nil, err
	}
	return a.r.svc.ScanStateDirs(ctx, id, parentRel)
}

func (a scanStateAdapter) RootRecord(rootID string) (scan.RootRecord, bool, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return scan.RootRecord{}, false, err
	}
	rec, ok, err := a.r.svc.ScanStateRootRecord(ctx, id)
	if err != nil || !ok {
		return scan.RootRecord{}, ok, err
	}
	return scan.RootRecord{Device: rec.Device, Network: rec.Network, FileCount: rec.FileCount,
		DirTimesUnreliable: rec.DirTimesUnreliable}, true, nil
}

// RootIdentitySamples reads a bounded set of already indexed recordings.
// The scanner uses their paths, sizes and mtimes to corroborate legacy mounts
// when the root directory itself no longer has its recorded fingerprint.
func (a scanStateAdapter) RootIdentitySamples(rootID string) ([]scan.Entry, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return nil, err
	}
	rows, err := a.r.svc.db.QueryContext(ctx, `SELECT relpath, disk_relpath, size, mtime
		FROM local_files WHERE root_id=? AND missing_since=0 AND kind IN (?,?)
		ORDER BY dir, relpath LIMIT 16`, id, KindVideo, KindStrm)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var samples []scan.Entry
	for rows.Next() {
		var e scan.Entry
		var mtime int64
		if err := rows.Scan(&e.RelPath, &e.DiskRelPath, &e.Size, &mtime); err != nil {
			return nil, err
		}
		e.ModTime = nanoOrZero(mtime)
		samples = append(samples, e)
	}
	return samples, rows.Err()
}

// --- scanner Sink, writing through the Service ---

type scanSinkAdapter struct{ r *Runner }

func (a scanSinkAdapter) Changes(ctx context.Context, batch []scan.Change) error {
	byRoot := map[int64][]Change{}
	var order []int64
	run, _ := ctx.Value(scanEpochKey{}).(*scanRunState)
	var arrDirs map[string]bool
	if run != nil && run.arrManagesRoot && run.arrIndex != nil && !run.explicitIdentify {
		arrDirs = make(map[string]bool)
	}
	for _, c := range batch {
		id, err := parseRootID(c.Entry.RootID)
		if err != nil {
			return err
		}
		if _, seen := byRoot[id]; !seen {
			order = append(order, id)
		}
		entry := scanEntryToLocal(c.Entry)
		if run != nil && entry.indexed.IndexRevision != "" && c.Op != scan.Missing {
			arr := run.arr[entry.RelPath]
			if run.arrIndex != nil && !c.VolumeOnly {
				var err error
				arr, err = run.arrIndex.info(ctx, entry.RelPath, a.r.opts.ArrMedia, true)
				if err != nil {
					return err
				}
			}
			entry.ownFacts = c.Entry.DiffersFromIndex()
			if info := arr.File; info != nil && !entry.ownFacts {
				facts := info.Info
				facts.Size, facts.FileSize = entry.Size, entry.Size
				probe := NewProbe(facts)
				probe.Info.Estimated = facts.Estimated
				probe.FromArr = true
				raw, err := probe.Marshal()
				if err != nil {
					return err
				}
				entry.arrProbe = string(raw)
			}
		}
		byRoot[id] = append(byRoot[id], Change{
			Op: Op(c.Op), Entry: entry, FromRelPath: c.FromRelPath,
			volumeOnly: c.VolumeOnly,
		})
		if !c.VolumeOnly {
			if arrDirs == nil {
				a.r.noteChange(id, c)
			} else {
				arrDirs[dirOf(entry.RelPath)] = true
				if c.FromRelPath != "" {
					arrDirs[dirOf(c.FromRelPath)] = true
				}
			}
		}
	}
	for _, id := range order {
		if err := a.r.svc.ApplyChanges(ctx, id, byRoot[id]); err != nil {
			return err
		}
		// Fingerprints go down after the changes they describe, so a
		// crash between the two re-walks the directory instead of
		// skipping files that were never stored.
		if err := a.r.flushDirs(ctx, id); err != nil {
			return err
		}
	}
	if len(arrDirs) > 0 {
		return run.arrIndex.queueMatching(ctx, arrDirs)
	}
	return nil
}

func (a scanSinkAdapter) DirSeen(rootID, rel string, fp scan.DirFingerprint) error {
	id, err := parseRootID(rootID)
	if err != nil {
		return err
	}
	a.r.mu.Lock()
	defer a.r.mu.Unlock()
	if rs := a.r.roots[id].run; rs != nil {
		rs.dirs = append(rs.dirs, DirFingerprint{RelPath: rel, ModTime: fp.ModTime, EntryCount: int64(fp.EntryCount), NamesHash: fp.NamesHash, DiskRelPath: fp.DiskRel})
	}
	return nil
}

func (a scanSinkAdapter) RootStatus(st scan.RootStatus) error {
	id, err := parseRootID(st.RootID)
	if err != nil {
		return err
	}
	a.r.mu.Lock()
	life := a.r.roots[id]
	a.r.mu.Unlock()
	rs := life.run
	firstOnline := st.Online && rs.epoch == 0
	epoch, err := a.r.svc.applyRootStatus(rs.ctx, rs.binding, scanStatusToLocal(st), firstOnline, rs.epoch)
	if err == nil && firstOnline {
		rs.epoch = epoch
		rs.verifiedDevice, rs.verifiedNetwork = st.Device, st.Network
		rs.deferMediaProbe = st.DeferMediaProbe
		observed := rs.binding
		observed.Network = st.Network
		if rs.arrManagesRoot {
			life.stopObserver()
		} else {
			a.r.ensureObserver(life, st.RootID, observed)
		}
	}
	return err
}

// --- run bookkeeping ---

func (r *Runner) runCtx(rootID string) (context.Context, int64, error) {
	id, err := parseRootID(rootID)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: bad root id %q", ErrInvalid, rootID)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if life := r.roots[id]; life != nil && life.run != nil {
		return life.run.ctx, id, nil
	}
	return r.baseCtx, id, nil
}

func (r *Runner) noteChange(id int64, c scan.Change) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rs := r.roots[id].run
	if rs == nil || rs.changedDirs == nil {
		return
	}
	rs.changedDirs[dirOf(c.Entry.RelPath)] = true
	for _, rel := range []string{c.Entry.RelPath, c.FromRelPath} {
		if strings.EqualFold(path.Base(rel), "tvshow.nfo") {
			if rs.nfoDirs == nil {
				rs.nfoDirs = make(map[string]bool)
			}
			rs.nfoDirs[dirOf(rel)] = true
		}
	}
	if c.FromRelPath != "" {
		rs.changedDirs[dirOf(c.FromRelPath)] = true
	}
}

func (r *Runner) flushDirs(ctx context.Context, id int64) error {
	r.mu.Lock()
	rs := r.roots[id].run
	if rs == nil || len(rs.dirs) == 0 {
		r.mu.Unlock()
		return nil
	}
	dirs := rs.dirs
	rs.dirs = nil
	r.mu.Unlock()
	return r.svc.UpsertDirs(ctx, id, dirs)
}

func (r *Runner) lifecycle(id int64) *rootLifecycle {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lifecycleLocked(id)
}

func (r *Runner) lifecycleLocked(id int64) *rootLifecycle {
	life := r.roots[id]
	if life == nil {
		life = &rootLifecycle{}
		r.roots[id] = life
	}
	return life
}

// beginWork registers background work before Close can begin waiting.
// The caller must call wg.Done when the work finishes.
func (r *Runner) beginWork() (context.Context, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, false
	}
	r.wg.Add(1)
	return r.baseCtx, true
}

// AddRoot registers a saved root's path for link resolution. The next
// scan installs its observer after validating the current binding.
func (r *Runner) AddRoot(ref RootRef) {
	id, err := parseRootID(ref.ID)
	if err != nil {
		return
	}
	life := r.lifecycle(id)
	if !life.mu.TryLock() {
		// The queued scan will register the latest path under the binding lock.
		return
	}
	defer life.mu.Unlock()
	r.scanner.SetRoot(scan.Root{ID: ref.ID, Path: ref.Path})
}

type scanEpochKey struct{}
type scanObserverKey struct{}

func scanEpoch(ctx context.Context) int64 {
	if run, _ := ctx.Value(scanEpochKey{}).(*scanRunState); run != nil {
		return run.epoch
	}
	return 0
}

// KickDir rescans one directory of a root in the background: the
// Arr webhook entry point, where an import names the folder that
// changed and nothing else may be walked.
func (r *Runner) KickDir(rootID, dirRel string) {
	r.kick(rootID, dirRel, modeTargeted, false)
}

// Kick runs an owner-requested rescan in the background.
func (r *Runner) Kick(rootID string) {
	r.kick(rootID, "", modeFull, true)
}

// KickScan scans a root after a source or its mappings are added.
func (r *Runner) KickScan(rootID string) {
	r.kick(rootID, "", modeFull, false)
}

func (r *Runner) kick(rootID, dirRel string, mode scanMode, retryFailed bool) {
	id, err := parseRootID(rootID)
	if err != nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	life := r.lifecycleLocked(id)
	ctx := r.baseCtx
	if !r.started {
		// Without a Start context, Close drains accepted scans. Other
		// background work still uses baseCtx so it can stop on Close.
		ctx = context.WithoutCancel(ctx)
	}
	life.queued++
	r.wg.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		defer func() {
			r.mu.Lock()
			life.queued--
			r.mu.Unlock()
		}()
		if _, err := r.run(ctx, rootID, dirRel, mode, retryFailed); err != nil && ctx.Err() == nil {
			r.log.Warn("local folders scan failed", "root", rootID, "dir", dirRel, "err", err)
		}
	}()
}

type scanMode uint8

const (
	modeFull scanMode = iota
	modePoll
	modeTargeted
)

// ScanRoot runs an explicit rescan of one root, then matches files and
// confirms removals.
func (r *Runner) ScanRoot(ctx context.Context, rootID string) (ScanSummary, error) {
	return r.run(ctx, rootID, "", modeFull, true)
}

// Rescan explicitly rescans a folder and retries its failed probes.
func (r *Runner) Rescan(ctx context.Context, rootID, dirRel string) (ScanSummary, error) {
	return r.run(ctx, rootID, dirRel, modeTargeted, true)
}

// PollOnce is one cheap check of a network root.
func (r *Runner) PollOnce(ctx context.Context, rootID string) (ScanSummary, error) {
	return r.run(ctx, rootID, "", modePoll, false)
}

// scanPart carries a scan over the pause in which another one had the folder.
type scanPart struct {
	again    bool // the scan made room and is not at its end
	binding  Root
	rest     *scan.Rest
	fullWalk bool
	split    bool // it made room before it was through the Arr's list
	sum      scan.Summary
	changed  map[string]bool
	nfo      map[string]bool
	arrDirs  map[string]bool
}

// run scans a folder or one directory of it. A scan of the whole folder makes
// room between two directories for one of a single directory, a film that Radarr
// just imported, and then goes on where it was.
func (r *Runner) run(ctx context.Context, rootID, dirRel string, mode scanMode, retryFailed bool) (ScanSummary, error) {
	part := &scanPart{}
	for {
		out, err := r.runPart(ctx, rootID, dirRel, mode, retryFailed, part)
		if err != nil || !part.again {
			return out, err
		}
		id, _ := parseRootID(rootID)
		for lock := r.svc.rootScanLock(id); lock.urgent.Load() > 0; {
			select {
			case <-ctx.Done():
				return out, ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
}

func (r *Runner) runPart(ctx context.Context, rootID, dirRel string, mode scanMode, retryFailed bool, part *scanPart) (ScanSummary, error) {
	part.again = false
	again, _ := ctx.Value(lookAgainKey{}).([]string)
	retryDir, err := normalizeDirPrefix(dirRel)
	if err != nil {
		return ScanSummary{}, err
	}
	id, err := parseRootID(rootID)
	if err != nil {
		return ScanSummary{}, err
	}
	life := r.lifecycle(id)
	oneFolder := mode == modeTargeted && retryDir != ""
	scanLock := r.svc.rootScanLock(id)
	if oneFolder {
		scanLock.urgent.Add(1)
	}
	life.mu.Lock()
	scanLock.Lock()
	if oneFolder {
		scanLock.urgent.Add(-1)
	}
	finishScan := sync.OnceFunc(func() {
		if ctx.Err() != nil {
			life.stopObserver()
			life.clearArrCheckpoint()
		}
		r.mu.Lock()
		life.run = nil
		r.mu.Unlock()
		scanLock.Unlock()
		life.mu.Unlock()
	})
	defer finishScan()
	began := time.Now()
	if err := ctx.Err(); err != nil {
		return ScanSummary{}, err
	}
	observer, _ := ctx.Value(scanObserverKey{}).(*scan.Watcher)
	if observer != nil && observer != life.observer {
		return ScanSummary{}, nil
	}
	root, err := r.svc.getRoot(ctx, id, true)
	if err != nil {
		return ScanSummary{}, err
	}
	rs := &scanRunState{
		rootID: root.ID, binding: root, changedDirs: map[string]bool{}, oneFolder: oneFolder,
		progress: ScanProgress{Phase: "walking"},
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer finishScan()
	r.mu.Lock()
	life.libraryID = root.LibraryID
	if life.activeScans == nil {
		life.activeScans = make(map[*scanRunState]context.CancelFunc)
	}
	life.activeScans[rs] = cancel
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(life.activeScans, rs)
		r.mu.Unlock()
	}()
	// Close the race between reading the root and registering the cancellation
	// hook for a library deleted on this node.
	root, err = r.svc.getRoot(ctx, id, true)
	if err != nil {
		return ScanSummary{}, err
	}
	rs.binding = root

	if life.binding.generation != root.generation || life.binding.Path != root.Path {
		if observer != nil {
			return ScanSummary{}, nil
		}
		life.stopObserver()
		life.clearArrCheckpoint()
		life.binding = root
	}
	r.scanner.SetRoot(scan.Root{ID: rootID, Path: root.Path})
	if err := r.svc.prepareRootBinding(ctx, root); err != nil {
		return ScanSummary{}, err
	}

	rs.explicitIdentify = retryFailed
	recoverWatch := observer != nil && !observer.Status(rootID).Watching
	if recoverWatch {
		mode, dirRel = modeFull, ""
	}
	var cleanupDue bool
	if mode != modeTargeted && !retryFailed {
		cleanupDue, err = r.svc.hasExpiredMissing(ctx, root.ID)
		if err != nil {
			return ScanSummary{}, err
		}
	}
	var arrRevision ArrRevision
	if r.opts.ArrScanRevision != nil {
		arrRevision, err = r.opts.ArrScanRevision(ctx, root)
		if err != nil {
			return ScanSummary{}, err
		}
	}
	rs.arrManagesRoot = r.opts.ArrManagesRoot != nil && r.opts.ArrManagesRoot(ctx, root)
	var previousIndex *arrScanIndex
	var checkPaths bool
	if (mode == modePoll || mode == modeTargeted && !retryFailed) && rs.arrManagesRoot && root.Online && !root.LastScanFinished.IsZero() &&
		arrRevision.Mappings != "" && arrRevision.Mappings == life.arrRevision.Mappings && life.arrCheckpoint != nil {
		unchanged, err := life.arrCheckpoint.foldersUnchanged(ctx)
		if err != nil {
			return ScanSummary{}, err
		}
		if mode == modePoll && unchanged && !cleanupDue && arrRevision == life.arrRevision {
			return ScanSummary{Status: RootStatus{RootID: rootID, Online: true, Device: root.DeviceID, Network: root.Network, Polling: true}}, nil
		}
		previousIndex = life.arrCheckpoint
		checkPaths = !unchanged
		if mode != modeTargeted {
			life.arrCheckpoint = nil
			defer previousIndex.close()
		}
	}
	if mode != modeTargeted || previousIndex == nil {
		life.clearArrCheckpoint()
	}

	var keepArrCheckpoint bool
	var arrSkipped scan.Summary
	if r.opts.ArrScanIndex != nil || r.opts.ArrForRoot != nil || r.opts.ArrForScan != nil {
		seen := make(map[string]bool)
		skip := func(rel, target string, err error) {
			dir := path.Dir(rel)
			if retryDir != "" && dir != retryDir && !strings.HasPrefix(dir, retryDir+"/") {
				return
			}
			if !seen[rel] {
				seen[rel] = true
				arrSkipped.RecordSkippedLink(rel, target, err)
			}
		}
		if r.opts.ArrScanIndex != nil && (r.opts.ArrScanRevision == nil || arrRevision.Mappings != "") {
			rs.arrIndex, err = newArrScanIndex(ctx)
			if err != nil {
				return ScanSummary{}, err
			}
			defer func() {
				if !keepArrCheckpoint {
					rs.arrIndex.close()
				}
			}()
			err = rs.arrIndex.fill(ctx, previousIndex, checkPaths, func(writer ArrScanWriter) error {
				var rejectErr error
				var report func(string, string, error)
				if rs.arrManagesRoot {
					report = func(rel, target string, cause error) {
						if rejectErr == nil {
							rejectErr = writer.Reject(rel, target, cause)
						}
					}
				}
				return errors.Join(r.opts.ArrScanIndex(ctx, root, report, writer), rejectErr)
			})
		} else if rs.arrManagesRoot && r.opts.ArrForScan != nil {
			rs.arr, err = r.opts.ArrForScan(ctx, root, skip)
		} else if r.opts.ArrForRoot != nil {
			rs.arr, err = r.opts.ArrForRoot(ctx, root)
		}
		if err != nil {
			return ScanSummary{}, err
		}
		rs.indexed = make(map[string]scan.IndexedFile)
		for rel, info := range rs.arr {
			if info.File == nil {
				continue
			}
			raw, err := json.Marshal(info)
			if err != nil {
				return ScanSummary{}, err
			}
			if info.File.Info.Estimated {
				// Reconcile older rows that stored incomplete Arr facts as a finished probe.
				raw = append([]byte("estimated Arr media\x00"), raw...)
			}
			rs.indexed[rel] = scan.IndexedFile{IndexKey: info.File.Key, IndexedSize: info.File.Size, PreviousPath: info.File.PreviousPath, DiskRelPath: info.File.DiskRelPath,
				IndexRevision: fmt.Sprintf("%x", sha256.Sum256(raw))}
		}
	}
	ctx = context.WithValue(ctx, scanEpochKey{}, rs)
	rs.ctx = ctx
	if retryFailed {
		rs.newProbeFailures = make(map[int64]bool)
	}
	r.mu.Lock()
	life.run = rs
	r.mu.Unlock()
	// Fingerprints from an earlier path still describe the stored rows.
	rebound := mode != modeTargeted && root.generation != 0 && root.LastScanFinished.IsZero()
	if rs.arrManagesRoot {
		due := false
		if mode == modeFull && !retryFailed && !rebound {
			if due, err = r.fullWalkDue(ctx, root, fullWalkAfterStart); err != nil {
				return ScanSummary{}, err
			}
		}
		asked, _ := ctx.Value(fullWalkKey{}).(bool)
		rs.fullWalk = retryFailed || recoverWatch || rebound || due || asked || part.fullWalk
	}
	if part.changed != nil {
		if part.binding.generation == root.generation && part.binding.Path == root.Path && part.fullWalk == rs.fullWalk {
			rs.rest = part.rest
			rs.changedDirs, rs.nfoDirs = part.changed, part.nfo
		} else {
			part.sum = scan.Summary{}
		}
		if rs.arrIndex != nil {
			if err := rs.arrIndex.queueMatching(ctx, part.arrDirs); err != nil {
				return ScanSummary{}, err
			}
		}
	}
	rs.yieldFrom = time.Now().Add(time.Since(began))
	var sum scan.Summary
	switch {
	case again != nil:
		sum, err = r.scanner.RescanDirs(ctx, rootID, again)
	case retryFailed || recoverWatch || rebound || cleanupDue || rs.fullWalk && mode == modeFull:
		sum, err = r.scanner.RescanTree(ctx, rootID, dirRel)
	case mode == modeTargeted:
		sum, err = r.scanner.Rescan(ctx, rootID, dirRel)
	case mode == modePoll:
		sum, err = r.scanner.PollOnce(ctx, rootID)
	default:
		sum, err = r.scanner.ScanRoot(ctx, rootID)
	}
	if err == nil {
		sum.Merge(part.sum)
	}
	if err == nil && sum.Interrupted {
		if err := r.flushDirs(ctx, root.ID); err != nil {
			return ScanSummary{}, err
		}
		*part = scanPart{again: true, binding: root, rest: sum.Rest, fullWalk: rs.fullWalk, split: part.split || sum.Rest.InList(), arrDirs: map[string]bool{}}
		sum.Interrupted, sum.Rest = false, nil
		part.sum = sum
		r.mu.Lock()
		part.changed, part.nfo = rs.changedDirs, rs.nfoDirs
		r.mu.Unlock()
		if rs.arrIndex != nil {
			for after, first := "", true; ; first = false {
				dirs, err := rs.arrIndex.matchDirectoryPage(ctx, after, first)
				if err != nil {
					return ScanSummary{}, err
				}
				if len(dirs) == 0 {
					break
				}
				for _, dir := range dirs {
					part.arrDirs[dir] = true
				}
				after = dirs[len(dirs)-1]
			}
		}
		return ScanSummary{}, nil
	}
	rs.ownFiles = len(sum.Dropped) > 0
	if sum.Unlisted > 0 {
		r.log.InfoContext(ctx, "local folders hold files that Radarr or Sonarr doesn't list", "root", rootID, "files", sum.Unlisted, "first", sum.FirstUnlisted)
	}
	if len(sum.Recheck) > 0 {
		r.log.InfoContext(ctx, "local files held back, they are still being written", "root", rootID, "files", len(sum.Recheck), "first", sum.Recheck[0].RelPath)
	}
	if !rs.fullWalk { // a walk meets the Arr's links itself
		sum.SkippedLinks = append(sum.SkippedLinks, arrSkipped.SkippedLinks...)
		sum.RejectedLinkTargets = append(sum.RejectedLinkTargets, arrSkipped.RejectedLinkTargets...)
		sum.BrokenLinkCount += arrSkipped.BrokenLinkCount
	}
	out := ScanSummary{Status: scanStatusToLocal(sum.Status), FilesSeen: sum.FilesSeen, Changes: sum.Changes}
	if err != nil {
		return out, err
	}
	if !sum.Status.Online {
		life.stopObserver()
		// A missing mount cannot commit pending fingerprints or strikes.
		return out, nil
	}
	if err := r.flushDirs(ctx, root.ID); err != nil {
		return out, err
	}

	// A subtree scan cannot replace the counts for the entire folder.
	if dirRel == "" && again == nil {
		skipped := r.svc.summarizeSkippedLinks(sum)
		if rs.arrManagesRoot && rs.arrIndex != nil && !rs.fullWalk {
			skipped, err = r.svc.summarizeArrSkippedLinks(ctx, rs.arrIndex)
			if err != nil {
				return out, err
			}
		}
		if skipped.Count > 0 {
			r.log.WarnContext(ctx, "local folders scan skipped links", "root", rootID, "folder", root.Path, "count", skipped.Count)
		}
		if err := r.svc.saveSkippedLinkSummary(ctx, root, skipped); err != nil {
			return out, err
		}
	}

	r.mu.Lock()
	changedDirs := rs.changedDirs
	rs.changedDirs = nil
	r.mu.Unlock()
	var ierr error
	if rs.arrManagesRoot && rs.arrIndex != nil && !rs.explicitIdentify {
		if mode == modeFull {
			ierr = r.svc.selectIdentifyDirs(ctx, root.ID, false, func(dir string) error {
				return rs.arrIndex.selectMatchingDir(ctx, dir)
			})
		}
		if ierr == nil {
			ierr = r.identifyQueuedArrDirs(ctx, root, rs)
		}
	} else {
		ierr = r.identifyChanged(ctx, root, changedDirs, rs.nfoDirs, mode, retryFailed && mode == modeFull, retryDir, rs)
	}
	if ierr != nil && ctx.Err() == nil {
		// Matching failing (TMDB down, say) must not strand the
		// scan lifecycle: files stay unmatched for the next scan.
		r.log.Warn("local folders matching failed", "root", rootID, "err", ierr)
	}
	applied, err := r.svc.ApplyImportedMatches(ctx, root.ID)
	if err != nil && ctx.Err() == nil {
		r.log.Warn("local folders imported matches failed", "root", rootID, "err", err)
	}
	r.mu.Lock()
	newFailures := rs.newProbeFailures
	rs.newProbeFailures = nil
	r.mu.Unlock()
	// A returning file cannot clear its strike before it has settled.
	pending := make(map[string]bool, len(sum.Pending))
	for _, entry := range sum.Pending {
		pending[entry.RelPath] = true
	}
	complete := !sum.Incomplete && sum.DirsSkipped == 0 && (mode != modeTargeted || retryDir == "" && again == nil)
	if mode == modeTargeted && !complete {
		if sum.Changes > 0 || retryFailed || len(changedDirs) > 0 || applied > 0 {
			if err := r.svc.refreshCounts(ctx, root.ID); err != nil {
				return out, err
			}
		}
	} else if err := r.svc.markScanFinished(ctx, root.ID, complete); err != nil {
		return out, err
	}
	if rs.fullWalk && dirRel == "" && again == nil && ctx.Err() == nil {
		// Also when a folder or a link could not be read: it can stay that way.
		if err := r.svc.markFullWalk(ctx, root.ID); err != nil {
			return out, err
		}
	}
	// A film that the Arr dropped meanwhile can be in the part that was through:
	// the next poll compares the whole list.
	if complete && !part.split && ierr == nil && ctx.Err() == nil && rs.arrManagesRoot && arrRevision.Mappings != "" && rs.arrIndex != nil && len(sum.Pending) == 0 {
		life.clearArrCheckpoint()
		life.arrCheckpoint, life.arrRevision = rs.arrIndex, arrRevision
		keepArrCheckpoint = true
	}
	finishScan()
	// Radarr may be about to delete the file of a film it no longer lists.
	r.recheckPending(rootID, append(sum.Recheck, sum.Dropped...))
	probedFiles, perr := r.probeChanged(ctx, root, retryFailed, retryDir, newFailures, pending, rs)
	if perr != nil && ctx.Err() == nil {
		r.log.Debug("local folders probing incomplete", "root", rootID, "err", perr)
	}

	reviewStored := mode == modeFull && r.opts.ExpectedRuntime != nil
	var reviewErr error
	if reviewStored {
		reviewErr = r.reviewStoredMatches(ctx, root)
		if errors.Is(reviewErr, ErrRootOffline) {
			reviewErr = nil
		}
	}
	if probedFiles || reviewStored {
		scanLock.Lock()
		err := r.svc.refreshCounts(ctx, root.ID)
		scanLock.Unlock()
		if err != nil {
			return out, errors.Join(reviewErr, err)
		}
	}
	if reviewErr != nil {
		return out, reviewErr
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if err := r.materializePending(ctx, root.ID); err != nil && ctx.Err() == nil {
		r.log.Warn("local catalogue work could not be saved", "root", rootID, "err", err)
	}
	if r.opts.OnScanFinished != nil && ctx.Err() == nil {
		r.opts.OnScanFinished(ctx, root)
	}
	return out, nil
}

// fullWalkKey asks a scan to look beyond the files that an Arr lists: the daily
// walk, and the second look at files that were still being written.
type fullWalkKey struct{}

// lookAgainKey limits a scan to some directories, for one second look at all of
// them: a scan each would read the Arr's whole list each time.
type lookAgainKey struct{}

// Quick scans of a folder that Radarr or Sonarr manages only look at the files
// they list. A full walk finds what they don't: a film put there by hand, and
// one Ether knew before that was changed or deleted. It runs when the owner
// presses Scan, once a day in the quiet hours, and after a start if the last
// one is more than a day old.
const (
	fullWalkAfterStart = 24 * time.Hour
	fullWalkDaily      = 20 * time.Hour // the quiet hours open at the same time every day
	fullWalkRetry      = time.Hour      // after a daily walk that failed
)

func (r *Runner) fullWalkDue(ctx context.Context, root Root, every time.Duration) (bool, error) {
	last, err := r.svc.lastFullWalk(ctx, root.ID)
	return err == nil && r.now().Sub(last) >= every, err
}

// dailyWalkDue reports a managed folder whose full walk is due now.
func (r *Runner) dailyWalkDue(ctx context.Context, root Root) bool {
	if r.opts.ArrManagesRoot == nil || r.opts.QuietTime != nil && !r.opts.QuietTime() {
		return false
	}
	r.mu.Lock()
	failed := r.walkFailed[root.ID]
	r.mu.Unlock()
	if r.now().Sub(failed) < fullWalkRetry {
		return false
	}
	due, err := r.fullWalkDue(ctx, root, fullWalkDaily)
	return err == nil && due && r.opts.ArrManagesRoot(ctx, root)
}

// recheckPending schedules one second look at files that were still being
// copied, once they have had time to settle, and at files the Arr dropped.
func (r *Runner) recheckPending(rootID string, pending []scan.Entry) {
	if len(pending) == 0 {
		return
	}
	dirs := map[string]bool{}
	for _, e := range pending {
		dirs[dirOf(e.RelPath)] = true
	}
	delay := r.opts.SettleAge + 5*time.Second
	if r.opts.SettleAge <= 0 {
		delay = 35 * time.Second
	}
	ctx, ok := r.beginWork()
	if !ok {
		return
	}
	go func() {
		defer r.wg.Done()
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if err := r.lookAgain(ctx, rootID, slices.Sorted(maps.Keys(dirs))); err != nil && ctx.Err() == nil {
			r.log.Debug("settle recheck failed", "root", rootID, "dirs", len(dirs), "err", err)
		}
	}()
}

func (r *Runner) lookAgain(ctx context.Context, rootID string, dirs []string) error {
	ctx = context.WithValue(context.WithValue(ctx, fullWalkKey{}, true), lookAgainKey{}, dirs)
	_, err := r.run(ctx, rootID, "", modeTargeted, false)
	return err
}

// --- matching ---

// identifyWindow bounds one Identify call's entries, so matching a
// first scan of a million files costs the same memory as matching a
// hundred: directories accumulate until the window fills, then the
// batch is identified and stored before the next window starts.
const identifyWindow = 2000

func (r *Runner) identifyQueuedArrDirs(ctx context.Context, root Root, run *scanRunState) error {
	for after, first := "", true; ; first = false {
		dirs, err := run.arrIndex.matchDirectoryPage(ctx, after, first)
		if err != nil || len(dirs) == 0 {
			return err
		}
		selected := make(map[string]bool, len(dirs))
		for _, dir := range dirs {
			selected[dir] = true
		}
		if err := r.identifyChanged(ctx, root, selected, nil, modePoll, false, "", run); err != nil {
			return err
		}
		after = dirs[len(dirs)-1]
	}
}

// identifyChanged matches unresolved files in the given directories
// and their two nearest ancestors, where title-level NFOs may live.
// A full scan also rechecks stored unresolved files and applies newly
// available Arr IDs. Directories are processed in sorted, bounded windows: a
// window never splits a directory from its descendants (a Subs folder
// stays with its videos), and NFO entries from an ancestor directory
// are carried into the next window as context, so results match one
// whole-tree call without holding the whole tree in memory.
func (r *Runner) identifyChanged(ctx context.Context, root Root, changedDirs, nfoDirs map[string]bool, mode scanMode, refreshLegacy bool, subtree string, run *scanRunState) error {
	r.setScanProgress(run, "matching", 0, 0)
	if len(changedDirs) == 0 && mode == modePoll {
		return nil
	}
	// A show NFO can identify videos in unchanged season folders.
	for dir := range nfoDirs {
		parents := []string{dir}
		for len(parents) > 0 {
			children, err := r.svc.scanStateChildren(ctx, root.ID, parents, nil)
			if err != nil {
				return err
			}
			for _, child := range children {
				changedDirs[child] = true
			}
			parents = children
		}
	}
	if r.opts.BeginIdentify != nil {
		ctx = r.opts.BeginIdentify(ctx)
	}
	base := r.identifyOptions(ctx, root)
	if mode != modePoll {
		if err := r.svc.dirsNeedingIdentify(ctx, root.ID, base.Arr, changedDirs, mode == modeFull, refreshLegacy, subtree); err != nil {
			return err
		}
	}
	dirs := make([]string, 0, len(changedDirs))
	for d := range changedDirs {
		dirs = append(dirs, d)
	}
	// Iterate only the original paths so newly added ancestors don't
	// themselves expand the two-level matching window.
	for _, d := range dirs {
		for depth := 0; d != "" && depth < 2; depth++ {
			d = dirOf(d)
			changedDirs[d] = true
		}
	}
	// A retry of a video still needs subtitle entries in its unchanged
	// Subs directory and any nested per-video directories.
	parents := dirs[:0]
	for d := range changedDirs {
		parents = append(parents, d)
	}
	subs, err := r.svc.scanStateChildren(ctx, root.ID, parents, func(rel string) bool {
		return identify.IsSubtitleFolder(path.Base(rel))
	})
	if err != nil {
		return err
	}
	nested, err := r.svc.scanStateChildren(ctx, root.ID, subs, nil)
	if err != nil {
		return err
	}
	for _, dir := range subs {
		changedDirs[dir] = true
	}
	for _, dir := range nested {
		changedDirs[dir] = true
	}
	dirs = parents[:0]
	for d := range changedDirs {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	r.setScanProgress(run, "matching", 0, len(dirs))

	searches := &boundedSearchCache{inner: base.Searcher, cache: map[searchCacheKey][]identify.Candidate{}}

	var batch []identify.Entry
	var files map[string]identifyFile
	lastDir := ""
	flush := func(nextDir string) error {
		if len(batch) == 0 {
			return nil
		}
		if err := r.identifyBatch(ctx, root, base, searches, batch, files); err != nil {
			return err
		}
		// Carry ancestor NFO entries into the next window: a
		// tvshow.nfo in the title folder is context for the
		// season folders below it.
		carry := batch[:0]
		for _, e := range batch {
			if e.Kind == identify.KindNFO && nextDir != "" {
				if d := dirOf(e.RelPath); d == nextDir || strings.HasPrefix(nextDir, d+"/") {
					carry = append(carry, e)
				}
			}
		}
		clear(batch[len(carry):])
		batch = carry
		clear(files)
		return nil
	}
	for i, dir := range dirs {
		if len(batch) >= identifyWindow && lastDir != "" && !strings.HasPrefix(dir, lastDir+"/") {
			if err := flush(dir); err != nil {
				return err
			}
			r.setScanProgress(run, "matching", i, len(dirs))
		}
		need, err := r.svc.filesNeedingIdentify(ctx, root.ID, dir)
		if err != nil {
			return err
		}
		for _, f := range need {
			batch = append(batch, identify.Entry{RelPath: f.relPath, Size: f.size, Kind: identify.Kind(f.kind), ModTime: nanoOrZero(f.mtime)})
			if f.kind == KindVideo || f.kind == KindStrm || f.kind == KindDisc {
				if files == nil {
					files = make(map[string]identifyFile)
				}
				files[f.relPath] = f
			}
		}
		lastDir = dir
		if len(batch) == 0 {
			r.setScanProgress(run, "matching", i+1, len(dirs))
		}
	}
	if err := flush(""); err != nil {
		return err
	}
	r.setScanProgress(run, "matching", len(dirs), len(dirs))
	return nil
}

// identifyBatch identifies one window of entries and stores the
// proposals. The Arr map is cut down to this window's files first:
// Identify copies and normalises it per call, and a whole-root map
// would make every window pay for every Arr file.
func (r *Runner) identifyBatch(ctx context.Context, root Root, base identify.Options, searches *boundedSearchCache, entries []identify.Entry, files map[string]identifyFile) error {
	hasItem := false
	for _, e := range entries {
		if e.Kind == identify.KindVideo || e.Kind == identify.KindDisc || e.Kind == identify.KindStrm {
			hasItem = true
			break
		}
	}
	if !hasItem {
		return nil
	}
	opts := base
	if base.Searcher != nil {
		opts.Searcher = searches
	}
	if len(base.Arr) > 0 {
		opts.Arr = make(map[string]identify.ArrInfo, min(len(base.Arr), len(entries)))
		for _, e := range entries {
			if info, ok := base.Arr[e.RelPath]; ok {
				opts.Arr[e.RelPath] = info
			}
		}
	}
	if run, _ := ctx.Value(scanEpochKey{}).(*scanRunState); run != nil && run.arrIndex != nil {
		opts.Arr = make(map[string]identify.ArrInfo, len(entries))
		for _, e := range entries {
			info, err := run.arrIndex.info(ctx, e.RelPath, r.opts.ArrMedia, false)
			if err != nil {
				return err
			}
			if info.Kind != "" {
				opts.Arr[e.RelPath] = info
			}
		}
	}
	var matchError error
	opts.OnMatchError = func(_ string, err error) {
		if matchError == nil {
			matchError = err
		}
	}
	opts.RefreshMatch = func(rel, evidence, arrEvidence string) bool {
		f := files[rel]
		if f.manual {
			return false
		}
		previous := strings.TrimPrefix(strings.TrimPrefix(f.matchEvidence, "retry:"), "moved:")
		if strings.HasPrefix(f.matchEvidence, "retry:") {
			return true
		}
		if f.source == "arr" && (f.state == StateMatched || f.state == StateNeedsLook) {
			return arrEvidence != "" && (f.storedStack || arrEvidence != f.arrEvidence || evidence != previous)
		}
		if previous == "review:"+evidence {
			return arrEvidence != ""
		}
		return arrEvidence != "" || evidence != previous ||
			f.state == StateUnmatched || f.state == StateNeedsLook || f.missingCoords ||
			(f.source == "nfo" && f.key == 0 && f.state == StateMatched)
	}
	var mediaType string
	if err := r.svc.db.QueryRowContext(ctx, "SELECT media_type FROM libraries WHERE id=?", root.LibraryID).Scan(&mediaType); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	opts.PersonalOnly = mediaType == string(core.TypeHomeVideo)
	props, err := identify.Identify(ctx, entries, opts)
	if err != nil {
		return err
	}
	if matchError != nil {
		r.log.WarnContext(ctx, "local folders title lookup will retry", "root", root.ID, "err", matchError)
	}
	local := make([]Proposal, 0, len(props))
	for _, p := range props {
		f, ok := files[p.RelPath]
		if f.secondary && len(p.Parts) == 0 {
			continue // secondary parts are context, not independent matches
		}
		if p.Source == "nfo" && len(p.Candidates) > 0 && p.Candidates[0].IDs.TMDB == 0 && r.opts.ResolveNFO != nil {
			p.Candidates[0].IDs.TMDB = r.opts.ResolveNFO(ctx, p.Candidates[0].IDs, string(p.Kind))
		}
		proposal := identifyProposalToLocal(p)
		proposal.preserveParts = opts.PersonalOnly
		proposal.scannedID, proposal.scannedMtime, proposal.scannedSize = f.id, f.mtime, f.size
		if !p.CompanionsOnly {
			r.resolveEpisodeCoordinates(ctx, p, &proposal)
		}
		if ok && !p.CompanionsOnly && f.kind == KindVideo {
			r.reviewShortMatch(ctx, root, File{ID: f.id}, &proposal)
		}
		local = append(local, proposal)
	}
	for lo := 0; lo < len(local); lo += identifyBatch {
		hi := min(lo+identifyBatch, len(local))
		if err := r.svc.ApplyProposals(ctx, root.ID, local[lo:hi]); err != nil {
			return err
		}
	}
	return nil
}

// Resolve non-numbered files before making them visible to playback.
func (r *Runner) resolveEpisodeCoordinates(ctx context.Context, parsed identify.Proposal, p *Proposal) {
	if p.Kind != identify.KindEpisode || p.NeedsLook || len(parsed.Candidates) == 0 ||
		(p.Source != "arr" && p.Confidence < MatchThreshold) {
		return
	}
	if p.Season >= 0 && len(p.Episodes) > 0 {
		return
	}
	if r.opts.ResolveEpisodeCoordinates != nil && (len(p.Absolute) > 0 || p.AirDate != "") {
		p.Coordinates = r.opts.ResolveEpisodeCoordinates(ctx, parsed.Candidates[0].IDs, p.Absolute, p.AirDate)
		if len(p.Coordinates) > 0 {
			p.Season = p.Coordinates[0].Season
			return
		}
	}
	p.NeedsLook = true
}

// reviewShortMatch runs before publishing an automatic match. Disc features
// and stacked files need a whole-feature duration rather than a part's probe.
func (r *Runner) reviewShortMatch(ctx context.Context, root Root, f File, p *Proposal) {
	if r.opts.ExpectedRuntime == nil || f.Manual || f.Unreadable || p.NeedsLook || p.Source == "arr" ||
		len(p.Candidates) == 0 || p.Confidence < MatchThreshold || len(p.Parts) > 1 ||
		(p.Kind != "movie" && p.Kind != "episode") {
		return
	}
	probe, ok := ParseProbe(f.Probe)
	if f.RootID == 0 {
		var err error
		probe, ok, err = r.svc.FileProbe(ctx, f.ID)
		if err != nil {
			return
		}
	}
	run, _ := ctx.Value(scanEpochKey{}).(*scanRunState)
	if !ok && r.opts.ProbeFile != nil && (run == nil || !run.deferMediaProbe) {
		// Identification carries only review facts. Resolve the complete
		// file for the probe target and callback when a new probe is needed.
		if f.RootID == 0 {
			full, err := r.svc.GetFile(ctx, f.ID)
			if err != nil {
				return
			}
			f = full
		}
		if f.probeFailed {
			return
		}
		completion, err := r.probeOne(ctx, root, f, func() scan.LinkResolver { return r.svc.linkResolver(ctx, root) }, nil, false)
		if err == nil && completion.storedID != 0 {
			probe, ok, _ = r.svc.FileProbe(ctx, f.ID)
		}
	}
	if ok {
		r.reviewProbeRuntime(ctx, f.ID, probe, p)
	}
}

func (r *Runner) reviewProbeRuntime(ctx context.Context, fileID int64, probe Probe, p *Proposal) {
	actual := probe.Info.Duration
	if probe.Info.Estimated || probe.Info.DurationEstimated || actual <= 0 {
		return
	}
	expected := r.opts.ExpectedRuntime(ctx, *p)
	p.runtimeReviewed = expected > 0
	p.NeedsLook = muchShorterThanTitle(actual, expected)
	if p.NeedsLook {
		r.log.Info("local file is much shorter than the matched title", "file_id", fileID,
			"file_duration", actual, "title_duration", expected)
	}
}

// boundedSearchCache shares one search de-duplication across identify
// windows (22 episodes of one show in different season folders still
// cost one search) without growing with the library: the cache is
// dropped whole when it fills. The identifier copies the candidates
// it scores, so sharing the slices is safe.
type boundedSearchCache struct {
	inner identify.Searcher
	mu    sync.Mutex
	cache map[searchCacheKey][]identify.Candidate
}

type searchCacheKey struct {
	query string
	year  int
	kind  string
}

const searchCacheLimit = 4096

func (c *boundedSearchCache) Search(ctx context.Context, query string, year int, kind string) ([]identify.Candidate, error) {
	key := searchCacheKey{query: query, year: year, kind: kind}
	c.mu.Lock()
	if hit, ok := c.cache[key]; ok {
		c.mu.Unlock()
		return hit, nil
	}
	c.mu.Unlock()
	out, err := c.inner.Search(ctx, query, year, kind)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if len(c.cache) >= searchCacheLimit {
		c.cache = map[searchCacheKey][]identify.Candidate{}
	}
	c.cache[key] = out
	c.mu.Unlock()
	return out, nil
}

// identifyOptions builds the identifier callbacks for one root: the
// injected searcher and checker, Arr identities when an Arr is
// configured, and a bounded NFO reader that stays inside the root.
func (r *Runner) identifyOptions(ctx context.Context, root Root) identify.Options {
	opts := identify.Options{
		Searcher: r.opts.Searcher, EpisodeChecker: r.opts.EpisodeChecker,
		AbsoluteMapper: r.opts.AbsoluteMapper,
	}
	if run, _ := ctx.Value(scanEpochKey{}).(*scanRunState); run != nil {
		opts.Arr = run.arr
	} else if r.opts.ArrForRoot != nil {
		if arr, err := r.opts.ArrForRoot(ctx, root); err == nil {
			opts.Arr = arr
		} else if ctx.Err() == nil {
			r.log.Debug("Arr identities unavailable; matching without them", "root", root.ID, "err", err)
		}
	}
	if root.ID > 0 {
		opts.ReadNFO = boundedNFO(root.Path, r.diskRelLookup(ctx, root.ID))
	} else {
		opts.ReadNFO = boundedNFO(root.Path, nil)
	}
	return opts
}

// diskRelLookup maps a normalised relpath to its on-disk form for the
// one directory being read from; it queries per directory, so nothing
// loads a whole tree.
func (r *Runner) diskRelLookup(ctx context.Context, rootID int64) func(string) (string, bool) {
	return func(rel string) (string, bool) {
		files, err := r.svc.ListFilesInDir(ctx, rootID, dirOf(rel))
		if err != nil {
			return "", false
		}
		for _, f := range files {
			if f.RelPath == rel && f.DiskRelPath != "" {
				return f.DiskRelPath, true
			}
		}
		return "", false
	}
}

// boundedNFO reads an .nfo file from inside the root only, capped at
// maxNFOBytes. Symlinks out of the root are refused (os.Root).
func boundedNFO(rootPath string, disk func(string) (string, bool)) func(string) ([]byte, error) {
	return func(rel string) ([]byte, error) {
		onDisk := rel
		if disk != nil {
			if d, ok := disk(rel); ok {
				onDisk = d
			}
		}
		osRel := filepath.FromSlash(strings.ReplaceAll(onDisk, "\\", "/"))
		if !filepath.IsLocal(osRel) {
			return nil, fmt.Errorf("%w: nfo path escapes the root", ErrInvalid)
		}
		root, err := os.OpenRoot(rootPath)
		if err != nil {
			return nil, err
		}
		defer func() { _ = root.Close() }()
		f, err := encguard.KeepOpen(root.Open(osRel))
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		data, err := io.ReadAll(io.LimitReader(f, maxNFOBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxNFOBytes {
			return nil, errors.New("nfo file is too large")
		}
		return data, nil
	}
}

// --- import probe ---

const probeBatch = 500

// deviceSemaphore returns the probe bound for one device. The
// limit comes from the first root seen on the device. Files that somebody
// opens have a bound of their own, so they never wait for an import.
func (r *Runner) deviceSemaphore(root Root, onDemand bool) chan struct{} {
	dev := root.DeviceID
	if dev == "" {
		dev = root.Path
	}
	if onDemand {
		dev += "\x00open"
	}
	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	if r.probeCh == nil {
		r.probeCh = map[string]chan struct{}{}
	}
	if ch, ok := r.probeCh[dev]; ok {
		return ch
	}
	limit := 2
	if root.Network && !onDemand {
		limit = 1
	}
	if r.opts.ProbeLimit != nil && !onDemand {
		if n := r.opts.ProbeLimit(root); n > 0 {
			limit = n
		}
	}
	ch := make(chan struct{}, limit)
	r.probeCh[dev] = ch
	return ch
}

// claimProbePass serializes probe passes without blocking a root scan.
func (r *Runner) claimProbePass(ctx context.Context, run *scanRunState) error {
	for ctx.Err() == nil {
		r.mu.Lock()
		active := r.probes[run.rootID]
		if active == nil {
			run.probeDone = make(chan struct{})
			run.progress = ScanProgress{Phase: "probing"}
			r.probes[run.rootID] = run
			r.mu.Unlock()
			return nil
		}
		r.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-active.probeDone:
		}
	}
	return ctx.Err()
}

type backgroundProbe struct {
	commitLock  *sync.Mutex
	retryFailed bool
	retryDir    string
	arrOnly     bool
}

// probeChanged reads eligible files in batches, bounded per device and
// behind the playback gate. The scan lock is only needed to save each result.
func (r *Runner) probeChanged(ctx context.Context, root Root, retryFailed bool, retryDir string, newFailures map[int64]bool, pending map[string]bool, run *scanRunState) (bool, error) {
	if r.opts.ProbeFile == nil {
		return false, nil
	}
	if err := r.claimProbePass(ctx, run); err != nil {
		return false, err
	}
	defer func() {
		r.mu.Lock()
		delete(r.probes, root.ID)
		close(run.probeDone)
		r.mu.Unlock()
	}()
	pass := backgroundProbe{commitLock: r.svc.rootLock(root.ID), retryFailed: retryFailed, retryDir: retryDir, arrOnly: run.arrManagesRoot && !run.fullWalk && !run.ownFiles || run.deferMediaProbe}
	var done, total int
	links := sync.OnceValue(func() scan.LinkResolver { return r.svc.linkResolver(ctx, root) })
	var after int64
	var changed bool
	for {
		files, err := r.svc.filesNeedingProbe(ctx, root.ID, after, probeBatch, retryFailed, retryDir, pass.arrOnly)
		if err != nil || len(files) == 0 {
			if err == nil {
				r.setScanProgress(run, "probing", done, done)
			}
			return changed, err
		}
		// Count once, after finding work. Unchanged roots skip the
		// extra index walk entirely.
		if after == 0 {
			total, err = r.svc.countProbeCandidates(ctx, root.ID, retryFailed, retryDir, pass.arrOnly)
			if err != nil && ctx.Err() == nil {
				r.log.DebugContext(ctx, "local folders probe count unavailable", "root", root.ID, "err", err)
			}
			r.setScanProgress(run, "probing", done, total)
		}
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return changed, err
			}
			after = f.ID
			if newFailures[f.ID] || pending[f.RelPath] {
				total = max(done, total-1)
				r.setScanProgress(run, "probing", done, total)
				continue
			}
			out, err := r.probeOne(ctx, root, f, links, &pass, false)
			if err != nil {
				return changed, err
			}
			if !out.attempted {
				total = max(done, total-1)
				r.setScanProgress(run, "probing", done, total)
				continue
			}
			_, err = r.completeProbe(ctx, root, out)
			changed = changed || out.storedID != 0 || out.failureChanged
			if err != nil {
				return changed, err
			}
			done++
			r.setScanProgress(run, "probing", done, max(done, total))
		}
	}
}

// completeProbe reviews just the row changed by a successful probe. Bulk
// scans recount at finish; lazy playback recounts only when health changes.
func (r *Runner) completeProbe(ctx context.Context, root Root, out probeCompletion) (bool, error) {
	refresh := out.failureChanged
	if out.storedID == 0 || r.opts.ExpectedRuntime == nil {
		return refresh, nil
	}
	files, err := r.svc.filesForRuntimeReview(ctx, root.ID, out.storedID, out.storedID)
	if err != nil || len(files) == 0 {
		return refresh, err
	}
	needsLook, err := r.reviewStoredMatch(ctx, root, files[0])
	return refresh || needsLook, err
}

// NotifyPlayed is the lazy-analysis trigger for a played local
// file (spec item 6): it fills in any missing probe for the played
// file and prepares the next episode (probe only)
// while this one plays and runs the app's OnPlayed hook. It is
// fire-and-forget off the Runner's own lifetime; nothing runs for
// a title nobody plays, and nothing sweeps the library.
func (r *Runner) NotifyPlayed(fileID int64) {
	r.NotifyPlayedForEpisode(fileID, core.EpisodeNumber{})
}

// NotifyPlayedForEpisode keeps the requested catalogue coordinate with the file.
func (r *Runner) NotifyPlayedForEpisode(fileID int64, episode core.EpisodeNumber) {
	ctx, ok := r.beginWork()
	if !ok {
		return
	}
	go func() {
		defer r.wg.Done()
		f, err := r.svc.GetFile(ctx, fileID)
		if err != nil {
			return
		}
		if f.ArrManaged() {
			if r.opts.OnPlayed != nil {
				r.opts.OnPlayed(ctx, f, episode)
			}
			return
		}
		if err := r.EnsureProbed(ctx, fileID); err != nil && ctx.Err() == nil {
			r.log.Debug("played file probe failed", "file", fileID, "err", err)
		}
		f, err = r.svc.GetFile(ctx, fileID)
		if err != nil {
			return
		}
		if root, err := r.svc.GetRoot(ctx, f.RootID); err != nil {
			return
		} else if deferred, err := scan.DeferMediaProbe(root.Path); err != nil || deferred {
			return
		}
		if r.opts.OnPlayed != nil {
			r.opts.OnPlayed(ctx, f, episode)
		}
		if next, ok, err := r.svc.NextEpisodeFile(ctx, fileID); err == nil && ok && !next.ArrManaged() {
			if err := r.EnsureProbed(ctx, next.ID); err != nil && ctx.Err() == nil {
				r.log.Debug("next episode probe failed", "file", next.RelPath, "err", err)
			}
		}
	}()
}

// ScheduleDetailProbe starts at most one detail probe per file. The runner
// owns cancellation, and the job keeps the viewer's library permissions.
func (r *Runner) ScheduleDetailProbe(viewer *core.User, rel core.Release, onReady func()) {
	fileID, ok := ParseGUID(rel.GUID)
	if !ok || viewer == nil || !rel.GrantedLocalFile() || r.opts.ProbeFile == nil {
		return
	}
	if _, active := r.detailProbes.LoadOrStore(fileID, struct{}{}); active {
		return
	}
	base, ok := r.beginWork()
	if !ok {
		r.detailProbes.Delete(fileID)
		return
	}
	viewCtx := core.WithCatalogViewer(base, viewer)
	go func() {
		defer r.wg.Done()
		defer r.detailProbes.Delete(fileID)
		ctx, cancel := context.WithTimeout(viewCtx, 20*time.Second)
		defer cancel()
		_, ready, err := r.ProbeDeferredRelease(ctx, rel, false)
		if err != nil && ctx.Err() == nil {
			r.log.DebugContext(ctx, "local file media facts unavailable", "file", fileID, "err", err)
		}
		if ready && onReady != nil {
			onReady()
		}
	}()
}

// ProbeDeferredRelease fills in the media facts of the selected release.
// Stacked releases need a probe for each part to expose their full timeline.
func (r *Runner) ProbeDeferredRelease(ctx context.Context, rel core.Release, played bool) (core.MediaInfo, bool, error) {
	fileID, ok := ParseGUID(rel.GUID)
	if !ok || !rel.GrantedLocalFile() || r.opts.ProbeFile == nil {
		return core.MediaInfo{}, false, nil
	}
	f, err := r.svc.GetFile(ctx, fileID)
	if err != nil || !probeKindEligible(f.Kind) {
		return core.MediaInfo{}, false, err
	}
	if f.ArrManaged() {
		info, ok := r.svc.ReleaseMediaInfo(ctx, rel)
		return info, ok, nil
	}
	_, root, f, err := r.svc.playbackFilePath(ctx, fileID)
	if err != nil {
		return core.MediaInfo{}, false, err
	}
	deferred, err := scan.DeferMediaProbe(root.Path)
	if err != nil || !deferred {
		return core.MediaInfo{}, false, err
	}
	stack, err := r.svc.stackManifest(ctx, fileID)
	if err != nil {
		return core.MediaInfo{}, false, err
	}
	if err := r.svc.validateRelease(ctx, f, stack, rel.GUID, rel.ID); err != nil {
		return core.MediaInfo{}, false, err
	}
	err = r.probeReleaseFiles(ctx, fileID, stack)
	if err != nil {
		return core.MediaInfo{}, false, err
	}
	if played && r.opts.OnPlayed != nil {
		if bg, ok := r.beginWork(); ok {
			go func() {
				defer r.wg.Done()
				if f, err := r.svc.GetFile(bg, fileID); err == nil {
					r.opts.OnPlayed(bg, f, rel.LocalEpisode)
				}
			}()
		}
	}
	info, ok := r.svc.ReleaseMediaInfo(ctx, rel)
	return info, ok, nil
}

func (r *Runner) probeReleaseFiles(ctx context.Context, fileID int64, stack stackManifest) error {
	if len(stack.members) == 0 {
		return r.ensureProbed(ctx, fileID, true)
	}
	for _, member := range stack.members {
		if err := r.ensureProbed(ctx, member.id, true); err != nil {
			return err
		}
	}
	return nil
}

// EnsureProbed prepares a file during ordinary local-disk playback warming.
func (r *Runner) EnsureProbed(ctx context.Context, fileID int64) error {
	return r.ensureProbed(ctx, fileID, false)
}

func (r *Runner) ensureProbed(ctx context.Context, fileID int64, onDemand bool) error {
	if r.opts.ProbeFile == nil {
		return nil
	}
	f, err := r.svc.GetFile(ctx, fileID)
	if err != nil {
		return err
	}
	if probe, ok := ParseProbe(f.Probe); f.ArrManaged() || ok && !probe.Info.Estimated ||
		f.probeFailed && (onDemand || f.MatchSource != "arr") {
		return nil
	}
	lock := r.svc.rootLock(f.RootID)
	if onDemand {
		// Somebody waits for this file. A scan holds the lock for as long as it
		// runs, also while it pauses for playback, so an open never asks for it:
		// persistProbe writes only to the version of the file that was read.
		_, err := r.opens.Do(ctx, fileID, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, r.probeMissing(ctx, fileID, true, lock)
		})
		return err
	}
	if err := lockForProbe(ctx, lock); err != nil {
		return err
	}
	defer lock.Unlock()
	return r.probeMissing(ctx, fileID, false, nil)
}

// probeMissing reads the facts a file still lacks. counts is taken, if free, to
// recount the folder; a scan that holds it recounts when it ends.
func (r *Runner) probeMissing(ctx context.Context, fileID int64, onDemand bool, counts *sync.Mutex) error {
	f, err := r.svc.GetFile(ctx, fileID)
	if err != nil {
		return err
	}
	if probe, ok := ParseProbe(f.Probe); f.ArrManaged() || ok && !probe.Info.Estimated ||
		f.probeFailed && (onDemand || f.MatchSource != "arr") {
		return nil
	}
	root, err := r.svc.GetRoot(ctx, f.RootID)
	if err != nil {
		return err
	}
	if !onDemand {
		if deferred, err := scan.DeferMediaProbe(root.Path); err != nil || deferred {
			return err
		}
	}
	out, err := r.probeOne(ctx, root, f, func() scan.LinkResolver { return r.svc.linkResolver(ctx, root) }, nil, onDemand)
	if err != nil {
		return err
	}
	refresh, err := r.completeProbe(ctx, root, out)
	if refresh && (counts == nil || counts.TryLock()) {
		if counts != nil {
			defer counts.Unlock()
		}
		err = errors.Join(err, r.svc.refreshCounts(ctx, root.ID))
	}
	return err
}

func lockForProbe(ctx context.Context, lock *sync.Mutex) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if lock.TryLock() {
		return nil
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if lock.TryLock() {
				return nil
			}
		}
	}
}

// A background probe takes the root lock only to commit. The device slot
// must already be released, since matching can probe while holding the lock.
func (r *Runner) probeOne(ctx context.Context, root Root, f File, links func() scan.LinkResolver, pass *backgroundProbe, onDemand bool) (probeCompletion, error) {
	probe, tried, probeErr := r.readProbe(ctx, root, f, links, pass, onDemand)
	if !tried {
		return probeCompletion{}, probeErr
	}
	if err := ctx.Err(); err != nil {
		return probeCompletion{}, err
	}
	var raw json.RawMessage
	if probeErr == nil {
		var err error
		raw, err = probe.Marshal()
		if err != nil {
			return probeCompletion{}, err
		}
	}
	if pass != nil {
		pass.commitLock.Lock()
	}
	out, err := r.svc.persistProbe(ctx, f, raw)
	if pass != nil {
		pass.commitLock.Unlock()
	}
	out.attempted = true
	if out.failureChanged && probeErr != nil {
		if pass == nil {
			r.mu.Lock()
			if life := r.roots[root.ID]; life != nil && life.run != nil && life.run.newProbeFailures != nil {
				life.run.newProbeFailures[f.ID] = true
			}
			r.mu.Unlock()
		}
		r.log.DebugContext(ctx, "local file probe failed", "root", root.ID, "file", f.RelPath, "err", probeErr)
	}
	if out.storedID != 0 && r.opts.AfterProbe != nil {
		r.opts.AfterProbe(ctx, root, f, probe)
	}
	return out, err
}

// playing reports playback from the root's device.
func (r *Runner) playing(root Root) bool {
	return r.opts.Gate != nil && r.opts.Gate.Busy(root.DeviceID)
}

func (r *Runner) waitForPlayback(ctx context.Context, root Root) error {
	for r.playing(root) {
		t := time.NewTimer(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	return nil
}

func (r *Runner) readProbe(ctx context.Context, root Root, f File, links func() scan.LinkResolver, pass *backgroundProbe, onDemand bool) (Probe, bool, error) {
	if !probeKindEligible(f.Kind) || !f.MissingSince.IsZero() || f.Unreadable {
		return Probe{}, false, nil
	}
	sem := r.deviceSemaphore(root, onDemand)
	for {
		if !onDemand {
			// Wait for playback without a slot in hand.
			if err := r.waitForPlayback(ctx, root); err != nil {
				return Probe{}, false, err
			}
		}
		select {
		case <-ctx.Done():
			return Probe{}, false, ctx.Err()
		case sem <- struct{}{}:
		}
		if onDemand || !r.playing(root) {
			break
		}
		<-sem
	}
	defer func() { <-sem }()
	if pass != nil {
		eligible, err := r.svc.isProbeCandidate(ctx, f, pass.retryFailed, pass.retryDir, pass.arrOnly)
		if err != nil || !eligible {
			return Probe{}, false, err
		}
	}
	// Disc folders probe at their main feature's first file; the
	// stored size then describes the whole feature.
	target, featureSize, ok := probeTarget(root, f, links())
	if !ok {
		return Probe{}, false, nil
	}
	// On-demand work may see a path replaced since the last scan.
	checkVersion := (onDemand || f.ArrManaged()) && f.Kind == KindVideo
	if checkVersion && !probeVersionMatches(f, target) {
		return Probe{}, false, nil
	}
	probe, err := r.opts.ProbeFile(ctx, target)
	if f.ArrManaged() && err == nil {
		video := probe.Info.Video()
		if video == nil || video.Codec == "" || probe.Info.Duration <= 0 || probe.Info.Container == "" || probe.Info.Estimated {
			err = errors.New("incomplete media facts for Arr file")
		}
	}
	if checkVersion && !probeVersionMatches(f, target) {
		return Probe{}, false, nil
	}
	if f.ArrManaged() && f.Kind == KindVideo {
		// Both version checks matched the scanner's stat of the mapped file.
		probe.Info.Size, probe.Info.FileSize = f.Size, f.Size
	} else if featureSize > 0 {
		probe.Info.Size = featureSize
	}
	return probe, true, err
}

func probeVersionMatches(f File, path string) bool {
	version, err := scan.ObserveFileVersion(path)
	return err == nil && !f.Version().Changed(version)
}

// probeTarget resolves the path to hand the prober. For stacked
// parts the file itself is probed (each part is its own row).
func probeTarget(root Root, f File, links scan.LinkResolver) (string, int64, bool) {
	onDisk := f.DiskRelPath
	if onDisk == "" {
		onDisk = f.RelPath
	}
	full := filepath.Join(root.Path, filepath.FromSlash(onDisk))
	if f.Kind == KindDisc && strings.EqualFold(filepath.Ext(full), ".iso") {
		// ffprobe cannot read an ISO filesystem; the disc engine
		// probes the feature at play time. Do not retry forever.
		return "", 0, false
	}
	if f.Kind == KindDisc && isDiscFolderPath(full, links.Open) {
		files, _, err := discFeatureFiles(full, links.Open)
		if err != nil || len(files) == 0 {
			return "", 0, false
		}
		var total int64
		for _, p := range files {
			if fi, err := discStat(p, links.Open); err == nil {
				total += fi.Size()
			}
		}
		first, err := links.Resolve(files[0])
		return first, total, err == nil
	}
	resolved, err := links.Resolve(full)
	return resolved, 0, err == nil
}

// Propose is the Identifier the folder preview uses: a pure matching
// pass over one directory's entries, with no store writes.
func (r *Runner) Propose(ctx context.Context, rootPath, _ string, entries []Entry) ([]Proposal, error) {
	asIdentify := make([]identify.Entry, len(entries))
	disk := map[string]string{}
	for i, e := range entries {
		asIdentify[i] = localEntryToIdentify(e)
		if e.DiskRelPath != "" {
			disk[e.RelPath] = e.DiskRelPath
		}
	}
	opts := identify.Options{
		Searcher: r.opts.Searcher, EpisodeChecker: r.opts.EpisodeChecker,
		AbsoluteMapper: r.opts.AbsoluteMapper,
		ReadNFO: boundedNFO(rootPath, func(rel string) (string, bool) {
			d, ok := disk[rel]
			return d, ok
		}),
	}
	root := Root{Path: rootPath}
	if r.opts.ArrForPreview != nil {
		if arr, err := r.opts.ArrForPreview(ctx, root, entries); err == nil {
			opts.Arr = arr
		}
	} else if r.opts.ArrForRoot != nil {
		if arr, err := r.opts.ArrForRoot(ctx, root); err == nil {
			opts.Arr = arr
		}
	}
	props, err := identify.Identify(ctx, asIdentify, opts)
	if err != nil {
		return nil, err
	}
	out := make([]Proposal, len(props))
	for i, p := range props {
		out[i] = identifyProposalToLocal(p)
	}
	return out, nil
}

// --- lifecycle: watcher, poll loop, startup catch-up ---

// Start registers every stored root, starts filesystem watching on
// local disks, polls the rest, and runs one catch-up scan per root for
// changes made while Ether was down. It returns at once; work runs in
// the background until Close or ctx ends.
func (r *Runner) Start(ctx context.Context) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return context.Canceled
	}
	ctx, cancel := context.WithCancel(ctx)
	// Other background work can already be using the context from before Start.
	previousCancel := r.cancel
	r.cancel = func() {
		cancel()
		previousCancel()
	}
	r.baseCtx, r.started = ctx, true
	r.wg.Add(1)
	r.mu.Unlock()
	defer r.wg.Done()

	roots, err := r.svc.ListRoots(ctx, 0)
	if err != nil {
		cancel()
		return err
	}
	for _, root := range roots {
		r.AddRoot(RootRef{ID: strconv.FormatInt(root.ID, 10), Path: root.Path})
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return context.Canceled
	}
	r.wg.Add(2)
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		r.pollLoop(ctx)
	}()
	go func() {
		defer r.wg.Done()
		for _, root := range roots {
			if ctx.Err() != nil {
				return
			}
			id := strconv.FormatInt(root.ID, 10)
			if _, err := r.run(ctx, id, "", modeFull, false); err != nil && ctx.Err() == nil {
				r.log.Warn("local folders startup scan failed", "root", id, "err", err)
			}
		}
	}()
	return nil
}

// Close refuses new work, stops watching and polling, and waits for accepted
// work. Scans kicked without Start drain; scans using Start's context can
// stop on cancellation.
func (r *Runner) Close() {
	r.mu.Lock()
	r.closed = true
	r.started = false
	r.cancel()
	lives := make([]*rootLifecycle, 0, len(r.roots))
	for _, life := range r.roots {
		lives = append(lives, life)
	}
	r.mu.Unlock()
	for _, life := range lives {
		life.mu.Lock()
		life.stopObserver()
		life.clearArrCheckpoint()
		life.mu.Unlock()
	}
	r.wg.Wait()
}

func (life *rootLifecycle) clearArrCheckpoint() {
	if life.arrCheckpoint != nil {
		life.arrCheckpoint.close()
		life.arrCheckpoint = nil
		life.arrRevision = ArrRevision{}
	}
}

// StopLibrary cancels admitted walks and follow-up probes after soft deletion.
// Future scans are rejected at admission, while the saved folder stays restorable.
func (r *Runner) StopLibrary(id core.LibraryID) {
	r.mu.Lock()
	var lives []*rootLifecycle
	for _, life := range r.roots {
		if life.libraryID != id {
			continue
		}
		for _, cancel := range life.activeScans {
			cancel()
		}
		lives = append(lives, life)
	}
	r.mu.Unlock()
	for _, life := range lives {
		if life.mu.TryLock() {
			life.stopObserver()
			life.clearArrCheckpoint()
			life.mu.Unlock()
		}
	}
}

func (life *rootLifecycle) stopObserver() {
	if life.observer != nil {
		life.observer.Close()
		life.observer = nil
	}
}

// ensureObserver runs under the binding lock, after a successful scan.
// Polling remains active until StartRoot has installed the entire tree.
func (r *Runner) ensureObserver(life *rootLifecycle, id string, root Root) {
	if root.Network {
		life.stopObserver()
		return
	}
	if life.observer != nil && life.observer.Status(id).Watching {
		return
	}
	r.mu.Lock()
	base, started := r.baseCtx, r.started
	r.mu.Unlock()
	if !started || base.Err() != nil {
		return
	}
	life.stopObserver()
	var w *scan.Watcher
	w = r.scanner.NewWatcher(scan.WatchOptions{
		Rescan: func(ctx context.Context, rootID, dirRel string) error {
			runCtx := context.WithValue(base, scanObserverKey{}, w)
			mode := modeTargeted
			if !w.Status(rootID).Watching {
				mode = modeFull
			}
			if _, ok := r.beginWork(); !ok {
				return nil
			}
			go func() {
				defer r.wg.Done()
				if _, err := r.run(runCtx, rootID, dirRel, mode, false); err != nil && runCtx.Err() == nil {
					r.log.Debug("watch rescan failed", "root", rootID, "dir", dirRel, "err", err)
				}
			}()
			return nil
		},
	})
	w.StartRoot(base, scan.Root{ID: id, Path: root.Path})
	life.observer = w
}

// pollLoop drives every root the watcher is not watching: network
// shares (events cannot see other machines' writes), watch-limit
// fallbacks, and roots that were offline when watching started. One
// PollOnce is incremental. On Windows it also checks directory names
// so case-only renames are visible when the timestamps match.
func (r *Runner) pollLoop(ctx context.Context) {
	interval := r.opts.PollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.pollOnceAll(ctx)
		}
	}
}

// hostSharedDue reports a watched folder that needs a check all the same: on a
// mount whose events miss the host's writes, one hour after the last scan ended.
func (r *Runner) hostSharedDue(ctx context.Context, root Root) bool {
	if r.now().Sub(root.LastScanFinished) < hostSharedInterval {
		return false
	}
	// A scan may have ended while the poll waited for this folder.
	current, err := r.svc.getRoot(ctx, root.ID, true)
	if err != nil || r.now().Sub(current.LastScanFinished) < hostSharedInterval {
		return false
	}
	shared, err := r.hostShared(root.Path)
	return err == nil && shared
}

func (r *Runner) now() time.Time {
	if r.opts.Clock != nil {
		return r.opts.Clock()
	}
	return time.Now()
}

func (r *Runner) pollOnceAll(ctx context.Context) {
	roots, err := r.svc.ListRoots(ctx, 0)
	if err != nil {
		if ctx.Err() == nil {
			r.log.Debug("local folders poll could not list roots", "err", err)
		}
		return
	}
	all := make(map[int64]bool, len(roots))
	for _, root := range roots {
		all[root.ID] = true
	}
	r.mu.Lock()
	var removed []int64
	for id := range r.roots {
		if !all[id] {
			removed = append(removed, id)
		}
	}
	r.mu.Unlock()
	for _, id := range removed {
		life := r.lifecycle(id)
		life.mu.Lock()
		life.stopObserver()
		life.clearArrCheckpoint()
		r.scanner.RemoveRoot(strconv.FormatInt(id, 10))
		life.mu.Unlock()
	}
	for _, root := range roots {
		if ctx.Err() != nil {
			return
		}
		id := strconv.FormatInt(root.ID, 10)
		life := r.lifecycle(root.ID)
		life.mu.Lock()
		watching := root.Online && life.binding.generation == root.generation &&
			life.observer != nil && life.observer.Status(id).Watching
		life.mu.Unlock()
		if watching && !r.hostSharedDue(ctx, root) {
			due, err := r.svc.hasExpiredMissing(ctx, root.ID)
			if err != nil || !due {
				continue
			}
		}
		if r.dailyWalkDue(ctx, root) {
			walk := context.WithValue(ctx, fullWalkKey{}, true)
			if _, err := r.run(walk, id, "", modeFull, false); err != nil && ctx.Err() == nil {
				r.log.Warn("local folders daily walk failed", "root", id, "err", err)
				r.mu.Lock()
				r.walkFailed[root.ID] = r.now()
				r.mu.Unlock()
			}
			continue
		}
		if _, err := r.PollOnce(ctx, id); err != nil && ctx.Err() == nil {
			r.log.Debug("local folders poll failed", "root", id, "err", err)
		}
	}
}
