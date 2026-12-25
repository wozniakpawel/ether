// Package scan is the incremental local-files scanner for Ether 0.4.
//
// It does no database work and never deletes anything: prior state comes in
// through [State], and changes go out in batches through callbacks. The
// caller persists directory fingerprints ([Sink.DirSeen] and optionally
// [DirRemover.DirRemoved]) and applies changes.
//
// Two-strike removal contract: a file that disappears while its root is
// online is reported once as [Missing] — a single strike. The caller
// moves struck entries out of the state [State.Files] returns, keeps them
// aside, and confirms the removal only after a later scan of that root
// completes online without the entry reappearing. If it reappears it is
// reported as [Added] again, and the caller matches it to the struck
// entry by [FileKey] and clears the strike. While a root is offline (missing,
// unreadable, empty after holding files, or on a different device than the
// one recorded — a dropped share showing an empty mount point), the scanner
// emits a [RootStatus] with Online false and no Missing changes at all.
// Nothing in this package ever says "deleted".
//
// Memory stays flat however many files there are: the walk streams one
// directory at a time, prior state is loaded per directory, and the only
// cross-directory buffer is a bounded window used to pair moves.
package scan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// FileKey is a stable file identity: dev+inode on unix, volume serial +
// file index on Windows. Zero (either component zero) means the filesystem
// has no stable identity.
type FileKey struct{ Volume, Index uint64 }

// IsZero reports whether the key carries no usable file identity. Both
// volume and index must be non-zero so filesystems that report a volume ID
// with a zero file index (such as some SMB, FAT, or FUSE mounts) fall back
// to size+mtime+name instead of colliding all entries onto one key.
func (k FileKey) IsZero() bool { return k.Volume == 0 || k.Index == 0 }

// ReplacedBy reports an identity change when both observations have a stable key.
func (k FileKey) ReplacedBy(other FileKey) bool {
	return !k.IsZero() && !other.IsZero() && k != other
}

// SameIndexOnDifferentVolume must be paired with verified storage continuity
// before the two keys can be treated as the same file.
func (k FileKey) SameIndexOnDifferentVolume(other FileKey) bool {
	return !k.IsZero() && !other.IsZero() && k.Index == other.Index && k.Volume != other.Volume
}

// FileVersion describes the filesystem evidence for a file's contents.
type FileVersion struct {
	Size    int64
	ModTime time.Time
	Key     FileKey
}

// Changed reports whether the observations describe different versions.
// An unknown identity falls back to size and modification time.
func (v FileVersion) Changed(other FileVersion) bool {
	return v.Size != other.Size || !v.ModTime.Equal(other.ModTime) || v.Key.ReplacedBy(other.Key)
}

// ObserveFileVersion reads the same size, mtime and file key used by scans.
func ObserveFileVersion(path string) (FileVersion, error) {
	info, err := os.Stat(path)
	if err != nil {
		return FileVersion{}, err
	}
	return FileVersion{Size: info.Size(), ModTime: info.ModTime(), Key: fileKeyOf(path, info)}, nil
}

// Kind classifies an entry by extension or disc-folder shape.
type Kind uint8

const (
	Other Kind = iota
	Video
	Subtitle
	NFO
	Image
	// Disc is a BDMV/ or VIDEO_TS/ folder reported as one entry, or an .iso.
	Disc
	Strm
)

// Entry is one file (or disc folder) found under a root.
type Entry struct {
	RootID string
	// RelPath is slash-separated and NFC-normalised, relative to the root.
	RelPath string
	Size    int64
	ModTime time.Time
	Key     FileKey
	Kind    Kind
	// DiskRelPath is the on-disk (un-normalised) form of RelPath, slash
	// separated. It equals RelPath unless a name arrived in NFD form.
	// Use it to open the file.
	DiskRelPath string
	// VerifiedRootVolume means Key.Volume was observed on the same root storage.
	VerifiedRootVolume bool
	ContentSample      string
	Unreadable         bool
	IndexedFile
}

// IndexedFile describes a file already identified by a folder manager.
// Revision is set even when the snapshot has no stable file ID.
type IndexedEntry struct {
	RelPath string
	IndexedFile
}

type IndexedSource interface {
	Page(context.Context, string, string, int) ([]IndexedEntry, error)
	Directory(context.Context, string) (map[string]IndexedFile, error)
	NextDirectory(context.Context, string) (string, bool, error)
	Record(context.Context, string) (IndexedFile, error)
	Unique(context.Context, string) (bool, error)
	OnDisk(context.Context, string) (bool, error)
}

type IndexedFile struct {
	IndexKey      string
	IndexRevision string
	IndexedSize   int64
	Reused        bool
	PreviousPath  string
	DiskRelPath   string
}

// Op is what happened to an entry.
type Op uint8

const (
	Added Op = iota
	Modified
	Moved
	// Missing is one strike only; see the package doc.
	Missing
)

// Change is one reported difference. FromRelPath is set for Moved only.
type Change struct {
	Op          Op
	Entry       Entry
	FromRelPath string
	// VolumeOnly changes the stored key without scheduling identification.
	VolumeOnly bool
}

// RootStatus reports a root's health at scan start and finish.
type RootStatus struct {
	RootID  string
	Online  bool
	Reason  string
	Device  string
	Network bool
	// DeferMediaProbe describes network and virtual mounts.
	DeferMediaProbe bool
	// PreviousDevice is the legacy identity this check verified for replacement.
	PreviousDevice string
	// FileKeyVolume is the current OS volume number for a stable mount or UUID.
	FileKeyVolume uint64
	// SameStorage records continuity with the stored root identity.
	SameStorage bool
	// DirTimesUnreliable is set when a full walk found changes inside a
	// directory whose fingerprint had not moved (some FUSE, mergerfs,
	// rclone and SMB mounts). The caller should persist it; that root is
	// then always full-walked, even for directories with matching times.
	DirTimesUnreliable bool
	// Watching is true when filesystem events drive rescans. Polling is
	// true when the caller must drive PollOnce (network share, or the OS
	// watch limit was hit).
	Watching bool
	Polling  bool
}

// DirFingerprint is what the scanner remembers about a directory.
type DirFingerprint struct {
	ModTime    time.Time
	EntryCount int
	NamesHash  string // case-sensitive directory listing fingerprint on Windows
	// DiskRel is the on-disk (un-normalised) rel path when it differs from
	// the NFC rel key (e.g. NFD folder names on Linux/NAS filesystems).
	DiskRel string
}

// RootRecord is what the scanner remembers about a root.
type RootRecord struct {
	// Device is the recorded device identity, or "" on first scan.
	Device             string
	Network            bool
	FileCount          int64
	DirTimesUnreliable bool
}

// State supplies prior scan state, loaded per directory. Never load the
// whole tree.
type State interface {
	// Dir returns the recorded fingerprint for a directory rel path
	// ("" is the root itself), and whether one exists.
	Dir(rootID, rel string) (DirFingerprint, bool, error)
	// Files returns the entries recorded directly inside dirRel.
	Files(rootID, dirRel string) ([]Entry, error)
	// Dirs returns the rel paths of directories recorded directly inside
	// parentRel.
	Dirs(rootID, parentRel string) ([]string, error)
	// RootRecord returns the recorded root identity, if any.
	RootRecord(rootID string) (RootRecord, bool, error)
}

// heldFolderState names the folders with files that Arr listed and that are
// marked unreadable. They are looked at again even when nothing in them changed.
type heldFolderState interface {
	HeldDirectories(rootID string) ([]string, error)
}

type indexedFolderState interface {
	IndexedDirectories(rootID string) ([]string, error)
}

// Sink receives scan output. All methods may be nil on [Scanner] fields.
type Sink interface {
	// Changes receives batches of about [Scanner.BatchSize] changes.
	Changes(ctx context.Context, batch []Change) error
	// DirSeen reports a directory's current fingerprint for persistence.
	DirSeen(rootID, rel string, fp DirFingerprint) error
	// RootStatus reports root health.
	RootStatus(status RootStatus) error
}

// DirRemover is an optional [Sink] extension notified when a previously
// recorded directory is no longer present while the root is online, so
// [State] implementations can drop stale directory fingerprints.
type DirRemover interface {
	DirRemoved(rootID, rel string) error
}

// Gate tells the scanner a device is busy (for example, playback is
// reading from it). It is checked between directories; while busy, the
// scan waits.
type Gate interface {
	Busy(device string) bool
}

// Root is one folder to scan.
type Root struct {
	ID   string
	Path string
}

// Summary is what one scan observed beyond the emitted changes.
type Summary struct {
	Status              RootStatus
	FilesSeen           int64
	DirsSeen            int64
	DirsSkipped         int64 // fingerprint unchanged, skipped the per-file diff
	Changes             int64
	Pending             []Entry // still settling, never emitted
	Recheck             []Entry // newly observed pending versions that need a follow-up
	SkippedLinks        []string
	BrokenLinkCount     int
	RejectedLinkTargets []string
	Unlisted            int64 // videos the folder manager doesn't list
	FirstUnlisted       string
	Dropped             []Entry // the manager no longer lists them, and they are still there
	// Interrupted: the scan made room for another one (Scanner.Yield). Rest is
	// what a walk had not reached.
	Interrupted   bool
	Rest          *Rest
	Incomplete    bool // an I/O error prevented a complete walk
	linksFollowed int  // links resolved to their destination in a listing
}

// Rest is where an interrupted scan goes on: in the manager's list, at the
// directory listed, or in the walk after it.
type Rest struct {
	inList bool
	listed string
	jobs   []dirJob
}

// InList reports that the scan had not come to the end of the manager's list.
func (r *Rest) InList() bool { return r != nil && r.inList }

type dirJob struct {
	rel, diskRel, abs string
	ancestors         []FileKey
	fromState         bool
}

// Merge adds what an earlier part of the same scan observed.
func (s *Summary) Merge(before Summary) {
	s.FilesSeen += before.FilesSeen
	s.DirsSeen += before.DirsSeen
	s.DirsSkipped += before.DirsSkipped
	s.Changes += before.Changes
	s.Pending = append(before.Pending, s.Pending...)
	s.Recheck = append(before.Recheck, s.Recheck...)
	s.Dropped = append(before.Dropped, s.Dropped...)
	s.SkippedLinks = append(before.SkippedLinks, s.SkippedLinks...)
	s.BrokenLinkCount += before.BrokenLinkCount
	s.RejectedLinkTargets = append(before.RejectedLinkTargets, s.RejectedLinkTargets...)
	s.Incomplete = s.Incomplete || before.Incomplete
	s.Unlisted += before.Unlisted
	if before.FirstUnlisted != "" {
		s.FirstUnlisted = before.FirstUnlisted
	}
}

var errYield = errors.New("scan: another scan of this folder waits")

type pendingSample struct {
	version  FileVersion
	observed time.Time
}

// Scanner walks roots incrementally. The zero value is usable once State
// and Sink are set; roots are registered with AddRoot.
type Scanner struct {
	State State
	Sink  Sink
	Gate  Gate
	// Clock supplies "now" for settle detection. Defaults to time.Now.
	Clock func() time.Time
	// SettleAge is how quiet a file must be before it is emitted.
	// Defaults to 30s.
	SettleAge time.Duration
	// BatchSize defaults to 500.
	BatchSize int
	// GateWait is the pause between Gate checks. Defaults to 100ms.
	GateWait time.Duration
	// Full forces a full walk even when fingerprints match. Full walks
	// still only stat; they never read files.
	Full bool

	// RegisteredPaths supplies current persisted targets independently of watchers.
	RegisteredPaths func(context.Context) []string
	// LinkPaths supplies the mount permissions for the root being scanned.
	LinkPaths     func(context.Context, Root) LinkPaths
	IndexedFiles  func(context.Context, Root) map[string]IndexedFile
	IndexedOnly   func(context.Context) bool
	IndexedSource func(context.Context) IndexedSource
	// Managed reports a full walk of a folder whose manager supplied IndexedSource.
	Managed func(context.Context) bool
	// Yield reports that somebody waits for this root. The scan then ends
	// before its next directory, and Resume supplies its Rest to go on.
	Yield  func(context.Context) bool
	Resume func(context.Context) *Rest

	// readDirFn is overridden in tests to inject mid-walk ReadDir errors.
	readDirFn func(abs string) ([]os.DirEntry, error)

	rootsMu   sync.RWMutex
	roots     []Root
	limiter   deviceLimiter
	pendingMu sync.Mutex
	pending   map[string]pendingSample
	// linkScopes holds, per root, the allowed folders all its links were
	// checked against, set by a complete scan. Guarded by pendingMu.
	linkScopes map[string]string
}

func (s *Scanner) now() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return time.Now()
}

func (s *Scanner) settleAge() time.Duration {
	if s.SettleAge > 0 {
		return s.SettleAge
	}
	return 30 * time.Second
}

func (s *Scanner) batchSize() int {
	if s.BatchSize > 0 {
		return s.BatchSize
	}
	return 500
}

// AddRoot registers a root. The path is cleaned; UNC and drive-letter
// paths are kept as the OS reports them.
func (s *Scanner) AddRoot(r Root) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	r.Path = filepath.Clean(r.Path)
	s.roots = append(s.roots, r)
}

// Roots returns the registered roots.
func (s *Scanner) Roots() []Root {
	s.rootsMu.RLock()
	defer s.rootsMu.RUnlock()
	return append([]Root(nil), s.roots...)
}

// SetRoot registers a root, replacing any earlier registration with
// the same ID (the owner pointed the root at a different folder).
func (s *Scanner) SetRoot(r Root) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	r.Path = filepath.Clean(r.Path)
	for i := range s.roots {
		if s.roots[i].ID == r.ID {
			s.roots[i] = r
			return
		}
	}
	s.roots = append(s.roots, r)
}

// RemoveRoot forgets a deleted binding.
func (s *Scanner) RemoveRoot(id string) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	for i, root := range s.roots {
		if root.ID == id {
			s.roots = append(s.roots[:i], s.roots[i+1:]...)
			return
		}
	}
}

func (s *Scanner) root(id string) (Root, bool) {
	s.rootsMu.RLock()
	defer s.rootsMu.RUnlock()
	for _, r := range s.roots {
		if r.ID == id {
			return r, true
		}
	}
	return Root{}, false
}

// ScanRoot scans one registered root.
func (s *Scanner) ScanRoot(ctx context.Context, rootID string) (Summary, error) {
	r, ok := s.root(rootID)
	if !ok {
		return Summary{}, fmt.Errorf("scan: unknown root %q", rootID)
	}
	return s.scan(ctx, r, "", "", false, false, nil)
}

// Rescan rescans one directory of a root (for watch events and Arr
// webhooks). dirRel is slash-separated and relative to the root; "" means
// the whole root. The target subtree is always listed, even when its
// fingerprints look unmoved, because the caller knows something changed.
func (s *Scanner) Rescan(ctx context.Context, rootID, dirRel string) (Summary, error) {
	r, ok := s.root(rootID)
	if !ok {
		return Summary{}, fmt.Errorf("scan: unknown root %q", rootID)
	}
	raw := slashClean(dirRel)
	return s.scan(ctx, r, normName(raw), raw, true, false, nil)
}

// RescanTree lists every directory in an owner-requested rescan, even
// when a file's contents changed without moving the parent directory's mtime.
func (s *Scanner) RescanTree(ctx context.Context, rootID, dirRel string) (Summary, error) {
	r, ok := s.root(rootID)
	if !ok {
		return Summary{}, fmt.Errorf("scan: unknown root %q", rootID)
	}
	raw := slashClean(dirRel)
	return s.scan(ctx, r, normName(raw), raw, true, true, nil)
}

// RescanDirs lists these directories and none below them, in one scan.
func (s *Scanner) RescanDirs(ctx context.Context, rootID string, dirs []string) (Summary, error) {
	r, ok := s.root(rootID)
	if !ok {
		return Summary{}, fmt.Errorf("scan: unknown root %q", rootID)
	}
	return s.scan(ctx, r, "", "", true, true, dirs)
}

// PollOnce is one cheap rescan of a root, for network shares where file
// watching cannot see other machines' writes. There are no hidden
// tickers: the caller owns the interval and calls this.
func (s *Scanner) PollOnce(ctx context.Context, rootID string) (Summary, error) {
	return s.ScanRoot(ctx, rootID)
}

type cachedIgnore struct {
	rel string
	set *ignoreSet
}

type scanRun struct {
	s             *Scanner
	root          Root
	rec           RootRecord
	haveRec       bool
	sum           Summary
	class         DeviceClass
	device        string
	force         bool // full walk
	forceDir      bool // targeted rescan: always list forceRel
	forceRel      string
	dirs          []string // only these, without what is below them
	batch         []Change
	pendingInDir  int
	moves         *moveBuffer
	now           time.Time
	offline       bool
	ignoreStack   []cachedIgnore
	links         LinkResolver
	linksChecked  bool // every link was checked against today's allowed folders
	sampleVolumes map[uint64]bool
	heldDirs      map[string]bool
	indexedDirs   map[string]map[string]IndexedFile
	indexedKeys   map[string]int
	indexedSource IndexedSource
	managed       bool   // a full walk of a folder that has a manager
	listAt        string // the directory of the manager's list that is next
}

func (s *Scanner) scan(ctx context.Context, root Root, onlyDir, onlyDiskRel string, targeted, force bool, dirs []string) (Summary, error) {
	if s.State == nil || s.Sink == nil {
		return Summary{}, errors.New("scan: State and Sink are required")
	}
	rec, haveRec, err := s.State.RootRecord(root.ID)
	if err != nil {
		return Summary{}, err
	}
	status, online := s.rootOnline(root, rec, haveRec)
	if err := s.Sink.RootStatus(status); err != nil {
		return Summary{Status: status}, err
	}
	if !online {
		return Summary{Status: status}, nil
	}
	run := &scanRun{
		s: s, root: root, rec: rec, haveRec: haveRec,
		device: status.Device, now: s.now(),
		force: force || s.Full || rec.DirTimesUnreliable, forceDir: targeted, forceRel: onlyDir, dirs: dirs,
		moves: newMoveBuffer(8192),
	}
	paths := LinkPaths{}
	if s.LinkPaths != nil {
		paths = s.LinkPaths(ctx, root)
	}
	roots := []string{root.Path}
	if s.RegisteredPaths != nil {
		roots = append(roots, s.RegisteredPaths(ctx)...)
	} else {
		for _, registered := range s.Roots() {
			roots = append(roots, registered.Path)
		}
	}
	run.links = NewLinkResolver(roots, paths)
	scope := run.links.scope()
	s.pendingMu.Lock()
	// Windows follows folder junctions differently from the resolver.
	checked := scope != "" && s.linkScopes[root.ID] == scope
	run.linksChecked = checked && !run.force && !targeted && runtime.GOOS != "windows"
	if !checked {
		delete(s.linkScopes, root.ID)
	}
	s.pendingMu.Unlock()
	run.sum.Status = status
	run.class = run.detectClass(status)
	if s.IndexedSource != nil {
		run.indexedSource = s.IndexedSource(ctx)
	}
	if run.indexedSource != nil {
		run.indexedDirs = make(map[string]map[string]IndexedFile, 1)
	} else if s.IndexedFiles != nil {
		run.indexedDirs = make(map[string]map[string]IndexedFile)
		run.indexedKeys = make(map[string]int)
		for rel, file := range s.IndexedFiles(ctx, root) {
			dir := slashClean(path.Dir(rel))
			if run.indexedDirs[dir] == nil {
				run.indexedDirs[dir] = make(map[string]IndexedFile)
			}
			run.indexedDirs[dir][rel] = file
			run.indexedKeys[file.IndexKey]++
		}
		if state, ok := s.State.(indexedFolderState); ok {
			dirs, err := state.IndexedDirectories(root.ID)
			if err != nil {
				return run.sum, err
			}
			for _, dir := range dirs {
				if _, ok := run.indexedDirs[dir]; !ok {
					run.indexedDirs[dir] = nil
				}
			}
		}
	}

	if state, ok := s.State.(heldFolderState); ok {
		dirs, err := state.HeldDirectories(root.ID)
		if err != nil {
			return run.sum, err
		}
		run.heldDirs = make(map[string]bool, len(dirs))
		for _, dir := range dirs {
			run.heldDirs[dir] = true
		}
	}

	run.managed = s.Managed != nil && s.Managed(ctx)
	var rest *Rest
	if s.Resume != nil {
		rest = s.Resume(ctx)
	}
	if rest.InList() {
		run.listAt = rest.listed
	}
	if (rest == nil || rest.inList) && (run.managed || s.IndexedOnly != nil && s.IndexedOnly(ctx)) {
		if err := run.reconcileIndexedFolders(ctx, onlyDir); errors.Is(err, errYield) {
			return run.interrupt(ctx, &Rest{inList: true, listed: run.listAt})
		} else if err != nil {
			return run.sum, err
		}
		if !run.managed {
			return run.finish(ctx)
		}
		if run.offline {
			return run.sum, nil
		}
		// The walk below reads what is stored now, and only adds the files
		// that the manager doesn't list.
		if err := run.settleMoves(ctx); err != nil {
			return run.sum, err
		}
	}

	startRel, startDiskRel, startAbs := onlyDir, onlyDiskRel, root.Path
	startFromState := false
	if onlyDir != "" {
		if fp, ok, err := s.State.Dir(root.ID, onlyDir); err == nil && ok && fp.DiskRel != "" && startDiskRel == onlyDir {
			startDiskRel = fp.DiskRel
		}
		startFromState = true
		startAbs = filepath.Join(root.Path, filepath.FromSlash(startDiskRel))
	}
	stack := []dirJob{{rel: startRel, diskRel: startDiskRel, abs: startAbs, fromState: startFromState}}
	if dirs != nil {
		stack = stack[:0]
		for _, dir := range slices.Backward(dirs) {
			stack = append(stack, dirJob{rel: dir, diskRel: dir, abs: filepath.Join(root.Path, filepath.FromSlash(dir)), fromState: true})
		}
	}
	if rest != nil && !rest.inList {
		stack = rest.jobs
	}
	for len(stack) > 0 {
		if run.offline {
			return run.sum, nil
		}
		if err := ctx.Err(); err != nil {
			return run.sum, err
		}
		job := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		subs, err := run.visitDir(ctx, job.rel, job.diskRel, job.abs, job.ancestors, job.fromState)
		if errors.Is(err, errYield) {
			return run.interrupt(ctx, &Rest{jobs: append(stack, job)})
		}
		if err != nil {
			return run.sum, err
		}
		if run.offline {
			return run.sum, nil
		}
		if dirs != nil {
			continue
		}
		// Append reversed so traversal is in name order.
		for i := len(subs) - 1; i >= 0; i-- {
			stack = append(stack, dirJob{
				rel:       subs[i].rel,
				diskRel:   subs[i].diskRel,
				abs:       subs[i].abs,
				ancestors: subs[i].ancestors,
				fromState: subs[i].fromState,
			})
		}
	}
	sum, err := run.finish(ctx)
	if err == nil && !run.offline && !targeted && !sum.Incomplete {
		s.pendingMu.Lock()
		if s.linkScopes == nil {
			s.linkScopes = make(map[string]string)
		}
		s.linkScopes[root.ID] = scope
		s.pendingMu.Unlock()
	}
	return sum, err
}

func (run *scanRun) detectClass(status RootStatus) DeviceClass {
	if status.Network {
		return ClassNetwork
	}
	return deviceClassFor(run.root.Path)
}

// checkOffline re-verifies that the root is still online (for example,
// before emitting Missing or after an I/O error mid-walk). If the root
// dropped out mid-walk, pending Missing changes are discarded and an
// offline RootStatus is reported immediately.
func (run *scanRun) checkOffline() (bool, error) {
	if run.offline {
		return true, nil
	}
	rec := run.rec
	haveRec := run.haveRec
	if run.device != "" {
		rec.Device = run.device
		rec.Network = run.sum.Status.Network
		haveRec = true
	}
	st, online := run.s.rootOnline(run.root, rec, haveRec)
	if online && run.device != "" && st.Device != run.device {
		// A successful legacy upgrade is only safe at the start of a walk.
		st.Online = false
		st.Reason = differentDevice
		online = false
	}
	if online {
		run.sum.Status.FileKeyVolume = st.FileKeyVolume
		return false, nil
	}
	run.offline = true
	run.batch = nil
	run.moves.clear()
	run.sum.Status = st
	if err := run.s.Sink.RootStatus(st); err != nil {
		return true, err
	}
	return true, nil
}

// ProbeRoot verifies the directory and stored mount identity without scanning
// its files or reporting a scanner status.
func ProbeRoot(root Root, record RootRecord) (RootStatus, bool) {
	return (&Scanner{}).rootOnline(root, record, true)
}

// rootOnline validates the same storage at scan start and before files
// can be marked missing. An offline root loses nothing.
func (s *Scanner) rootOnline(root Root, rec RootRecord, haveRec bool) (RootStatus, bool) {
	st := RootStatus{RootID: root.ID}
	info, err := os.Stat(root.Path)
	if err != nil || !info.IsDir() {
		st.Reason = "the folder is missing or cannot be read"
		return st, false
	}
	f, err := os.Open(root.Path)
	if err != nil {
		st.Reason = "the folder cannot be read"
		return st, false
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil || !info.IsDir() {
		st.Reason = "the folder cannot be read"
		return st, false
	}
	names, rerr := f.Readdirnames(1)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		st.Reason = "the folder cannot be read"
		return st, false
	}
	if len(names) == 0 && haveRec && rec.FileCount > 0 {
		st.Reason = "the folder is empty but held files before"
		return st, false
	}
	observed := storageFor(f)
	st.DeferMediaProbe = observed.volatile
	if reason := s.checkStorage(root, f, info, len(names), rec, observed, &st); reason != "" {
		st.Reason = reason
		return st, false
	}
	if strings.HasPrefix(st.Device, "mount:") || strings.HasPrefix(st.Device, "uuid:") {
		st.FileKeyVolume = fileKeyOf(root.Path, info).Volume
		st.SameStorage = rec.Device == st.Device || st.PreviousDevice != ""
	}
	st.Online = true
	st.DirTimesUnreliable = rec.DirTimesUnreliable
	return st, true
}

type subDir struct {
	rel, diskRel, abs string
	ancestors         []FileKey
	fromState         bool
}

// visitDir lists one directory (or skips listing when its fingerprint is
// unchanged), diffs it against prior state, and returns subdirectories to
// visit.
func (run *scanRun) visitDir(ctx context.Context, rel, diskRel, abs string, ancestors []FileKey, fromState bool) ([]subDir, error) {
	s := run.s
	if err := run.waitGate(ctx); err != nil {
		return nil, err
	}
	priorFP, haveFP, err := s.State.Dir(run.root.ID, rel)
	if err != nil {
		return nil, err
	}
	if fromState && haveFP && priorFP.DiskRel != "" {
		diskRel = priorFP.DiskRel
		abs = filepath.Join(run.root.Path, filepath.FromSlash(diskRel))
	}
	if rel != "" && fromState {
		resolved, err := run.links.ResolveForScan(abs)
		if err != nil {
			// A missing directory retains the normal missing-tree handling.
			// A dangling link is still present on disk.
			if info, statErr := os.Lstat(abs); errors.Is(err, ErrLinkOutside) || statErr == nil && IsLink(info.Mode()) {
				run.sum.Incomplete = true
				run.skipLink(rel, resolved, err)
				return nil, nil
			}
		} else {
			abs = resolved
		}
		if run.forceDir && (run.forceRel == rel || run.dirs != nil) && run.isAncestorIgnored(rel, diskRel) {
			return nil, nil
		}
	}
	info, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if offline, oerr := run.checkOffline(); oerr != nil || offline {
				return nil, oerr
			}
			return nil, run.emitMissingTree(ctx, rel)
		}
		if !errors.Is(err, fs.ErrPermission) {
			if offline, oerr := run.checkOffline(); oerr != nil || offline {
				return nil, oerr
			}
		}
		run.sum.Incomplete = true
		return nil, nil // leave the directory inventory alone
	}
	run.sum.DirsSeen++
	knownSubs, err := s.State.Dirs(run.root.ID, rel)
	if err != nil {
		return nil, err
	}
	myKey := fileKeyOf(abs, info)
	childAncestors := append(append([]FileKey(nil), ancestors...), myKey)

	if run.indexedSource != nil {
		if err := run.loadIndexedDir(ctx, rel); err != nil {
			return nil, err
		}
	}
	_, indexed := run.indexedDirs[rel]
	canSkip := haveFP && !run.force && !indexed && !run.heldDirs[rel] && !(run.forceDir && run.forceRel == rel) && priorFP.ModTime.Equal(info.ModTime())
	if canSkip && runtime.GOOS != "windows" {
		return run.skipDirectory(knownSubs, childAncestors), nil
	}
	return run.listAndDiff(ctx, rel, diskRel, abs, info, priorFP, haveFP, canSkip, knownSubs, childAncestors)
}

// Recurse into known subdirs to check their own fingerprints. visitDir
// resolves their on-disk names from each subdir's DirFingerprint.DiskRel.
func (run *scanRun) skipDirectory(knownSubs []string, childAncestors []FileKey) []subDir {
	run.sum.DirsSkipped++
	subs := make([]subDir, 0, len(knownSubs))
	for _, rel := range knownSubs {
		subs = append(subs, subDir{
			rel:       rel,
			diskRel:   rel,
			abs:       filepath.Join(run.root.Path, filepath.FromSlash(rel)),
			ancestors: childAncestors,
			fromState: true,
		})
	}
	return subs
}

func (run *scanRun) waitGate(ctx context.Context) error {
	yield := func() bool { return run.s.Yield != nil && run.s.Yield(ctx) }
	if yield() {
		return errYield
	}
	if run.s.Gate == nil || run.forceDir && run.forceRel != "" {
		return nil // one folder is quickly read, and somebody waits for its film
	}
	wait := run.s.GateWait
	if wait <= 0 {
		wait = 100 * time.Millisecond
	}
	for run.s.Gate.Busy(run.device) {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		if yield() {
			return errYield
		}
	}
	return nil
}

// interrupt stores what the scan has found so far.
func (run *scanRun) interrupt(ctx context.Context, rest *Rest) (Summary, error) {
	if run.moves.hasMissing() {
		if offline, err := run.checkOffline(); offline || err != nil {
			return run.sum, err
		}
	}
	err := run.settleMoves(ctx)
	run.sum.Interrupted, run.sum.Rest = true, rest
	return run.sum, err
}

// finish flushes the move window and the final batch, then reports status.
func (run *scanRun) finish(ctx context.Context) (Summary, error) {
	if run.offline {
		return run.sum, nil
	}
	// Previously struck files may be confirmed even when this walk
	// found no new missing files. Recheck the mount in both cases.
	if run.moves.hasMissing() || run.haveRec || run.device != "" {
		if offline, oerr := run.checkOffline(); oerr != nil {
			return run.sum, oerr
		} else if offline {
			return run.sum, nil
		}
	}
	if err := run.settleMoves(ctx); err != nil {
		return run.sum, err
	}
	run.sum.Status.Online = true
	if err := run.s.Sink.RootStatus(run.sum.Status); err != nil {
		return run.sum, err
	}
	return run.sum, nil
}

func (run *scanRun) settleMoves(ctx context.Context) error {
	for _, c := range run.moves.drain() {
		if err := run.emitUnpaired(ctx, c); err != nil {
			return err
		}
	}
	return run.flush(ctx)
}

func (run *scanRun) emit(ctx context.Context, c Change) error {
	run.batch = append(run.batch, c)
	run.sum.Changes++
	if len(run.batch) >= run.s.batchSize() {
		return run.flush(ctx)
	}
	return nil
}

func (run *scanRun) flush(ctx context.Context) error {
	if len(run.batch) == 0 {
		return nil
	}
	b := run.batch
	run.batch = nil
	return run.s.Sink.Changes(ctx, b)
}

// emitMissingTree reports every recorded file under rel as Missing (one
// strike each), streaming per directory, and clears vanished directory
// fingerprints when the Sink implements [DirRemover].
func (run *scanRun) emitMissingTree(ctx context.Context, rel string) error {
	files, err := run.s.State.Files(run.root.ID, rel)
	if err != nil {
		return err
	}
	for _, f := range files {
		if listed, err := run.listed(ctx, f); err != nil {
			return err
		} else if listed {
			continue
		}
		if err := run.movesMissing(ctx, f); err != nil {
			return err
		}
	}
	subs, err := run.s.State.Dirs(run.root.ID, rel)
	if err != nil {
		return err
	}
	for _, sd := range subs {
		if err := run.emitMissingTree(ctx, sd); err != nil {
			return err
		}
	}
	if rel != "" {
		if dr, ok := run.s.Sink.(DirRemover); ok {
			if err := dr.DirRemoved(run.root.ID, rel); err != nil {
				return err
			}
		}
	}
	return nil
}

// movesMissing routes a missing entry through move pairing.
func (run *scanRun) movesMissing(ctx context.Context, e Entry) error {
	for _, c := range run.moves.addMissing(e) {
		if err := run.emitUnpaired(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

func slashClean(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.Trim(p, "/")
	if p == "." {
		return ""
	}
	return p
}
