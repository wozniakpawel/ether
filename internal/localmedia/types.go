// Package localmedia is the stored backbone for native local files (0.4):
// roots, files, matches, sidecars and personal items, plus the catalogue
// attachment that offers a matched file as a release on the title Ether
// already knows. The scan engine (internal/localmedia/scan) and the
// identifier (internal/localmedia/identify) feed it through the Scanner and
// Identifier interfaces defined here; wave 2 wires them together.
package localmedia

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
)

var (
	ErrInvalid       = errors.New("localmedia: invalid")
	ErrNotFound      = errors.New("localmedia: not found")
	ErrRootOffline   = errors.New("localmedia: root is offline")
	ErrConfirmNeeded = errors.New("localmedia: confirmation needed")
)

// MatchThreshold is the confidence bar. A proposal at or above it matches;
// below it the file goes to Needs a look. Arr-managed files (Source "arr")
// never pass through here: their identity is authoritative.
const MatchThreshold = 0.8

// FileKey is a stable filesystem identity: unix dev+inode, Windows volume
// serial + file index. Zero means the filesystem has none.
type FileKey struct{ Volume, Index uint64 }

func (k FileKey) IsZero() bool { return k.Volume == 0 && k.Index == 0 }

// Kind classifies a scanned entry.
type Kind uint8

const (
	KindOther Kind = iota
	KindVideo
	KindSubtitle
	KindNFO
	KindImage
	KindDisc // BDMV/VIDEO_TS folder or .iso
	KindStrm
)

// Entry is one scanned file, as emitted by the scanner.
type Entry struct {
	RootID  string
	RelPath string // slash-separated, NFC-normalised, relative to the root
	Size    int64
	ModTime time.Time
	Key     FileKey // zero when the filesystem has no stable identity
	Kind    Kind
	// DiskRelPath is the on-disk (un-normalised) form of RelPath; it
	// differs only when a name arrived in NFD form. Use it to open.
	DiskRelPath string
	// Unreadable marks an entry the scanner could see but not read.
	Unreadable bool
	// Verified by the scanner against the root's stable storage identity.
	verifiedRootVolume bool
	contentSample      string
	indexed            scan.IndexedFile
	arrProbe           string
	ownFacts           bool // Arr describes another version of this file
}

// Op is what happened to an entry. Missing is one strike, never "deleted".
type Op uint8

const (
	OpAdded Op = iota
	OpModified
	OpMoved
	OpMissing
)

// Change is one scanner result. FromRelPath is set for OpMoved.
type Change struct {
	Op          Op
	Entry       Entry
	FromRelPath string
	volumeOnly  bool
}

// RootStatus is a scanner report about a root as a whole.
type RootStatus struct {
	RootID  string
	Online  bool
	Reason  string // plain words when offline ("folder missing", "drive offline")
	Device  string
	Network bool
	// PreviousDevice is the verified legacy device allowed to be replaced.
	PreviousDevice string
	// FileKeyVolume is the OS volume number of the stable root device.
	FileKeyVolume uint64
	// SameStorage records continuity with the stored root identity.
	SameStorage bool
	// DirTimesUnreliable means directory mtimes cannot be trusted here.
	DirTimesUnreliable bool
	// Watching: filesystem events drive rescans. Polling: the caller must
	// drive PollOnce (network share, or the OS watch limit was hit).
	Watching bool
	Polling  bool
}

// RootRef registers a root with the scanner.
type RootRef struct {
	ID   string
	Path string
}

// ScanSummary is what one scan observed beyond the emitted changes.
type ScanSummary struct {
	Status    RootStatus
	FilesSeen int64
	Changes   int64
}

// DirFingerprint records the last observed shape of one directory for incremental scans.
type DirFingerprint struct {
	RelPath     string
	DiskRelPath string
	ModTime     time.Time
	EntryCount  int64
	NamesHash   string
}

// Candidate is one possible title for a file.
type Candidate struct {
	TMDB  int64   `json:"tmdb,omitempty"`
	IMDB  string  `json:"imdb,omitempty"`
	TVDB  int64   `json:"tvdb,omitempty"`
	AniDB int64   `json:"anidb,omitempty"`
	Title string  `json:"title,omitempty"`
	Year  int     `json:"year,omitempty"`
	Kind  string  `json:"kind,omitempty"` // "movie" or "episode"
	Score float64 `json:"score,omitempty"`
}

// IDs returns the candidate in the catalogue's ID terms.
func (c Candidate) IDs() core.IDs { return core.IDs{TMDB: c.TMDB, IMDB: c.IMDB, TVDB: c.TVDB} }

// Sidecar is a subtitle (or similar) file beside a video.
type Sidecar struct {
	RelPath  string `json:"relPath"`
	Language string `json:"language,omitempty"`
	Forced   bool   `json:"forced,omitempty"`
	SDH      bool   `json:"sdh,omitempty"`
	Default  bool   `json:"default,omitempty"`
}

// Proposal is the identifier's answer for one video (or disc) entry.
type Proposal struct {
	RelPath     string
	Kind        string // "movie", "episode", "extra", "personal"
	Candidates  []Candidate
	Confidence  float64
	Source      string // "arr", "tag", "nfo", "parse+search"
	Season      int
	Episodes    []int
	Coordinates []EpisodeRef // resolved coordinates, possibly across seasons
	Absolute    []int
	AirDate     string
	Edition     string
	// VersionGroup groups copies of the same movie (4K and 1080p share one).
	VersionGroup string
	ExtraType    string // trailer/featurette/...
	ExtraOf      string // relpath of the owning title folder
	Parts        []string
	Sidecars     []Sidecar
	PersonalPath []string // folder chain kept for personal items
	// NeedsLook forces Needs a look even at a high Confidence (a tie
	// the identifier could not break with evidence).
	NeedsLook                            bool
	runtimeReviewed                      bool
	arrEvidence                          string
	matchEvidence                        string
	retryMatch                           bool
	companionsOnly                       bool
	scannedID, scannedMtime, scannedSize int64
	preserveParts                        bool
}

// Scanner runs roots. It mirrors internal/localmedia/scan.Scanner's
// surface (wave 1 A, built in parallel), so wave 2's wiring is a thin
// adapter: scan emits through its State/Sink interfaces, which the
// Service backs via ScanState* reads and ApplyChanges/UpsertDirs/
// ApplyRootStatus writes.
//
// Two-strike contract, as the scanner builds it: Missing is emitted ONCE,
// by the scan that first sees the file gone. The Service strikes the row
// and stops returning it from ScanStateFiles. Removal is confirmed by
// Service.ConfirmMissing after a later online scan completes without the
// file reappearing. A reappearing file is Added again and matched back to
// the struck row by path or FileKey, clearing the strike.
type Scanner interface {
	AddRoot(r RootRef)
	ScanRoot(ctx context.Context, rootID string) (ScanSummary, error)
	Rescan(ctx context.Context, rootID, dirRel string) (ScanSummary, error)
	PollOnce(ctx context.Context, rootID string) (ScanSummary, error)
}

// Identifier proposes matches for the entries of one directory. Arr-managed
// files short-circuit before this is called (Source "arr").
type Identifier interface {
	Propose(ctx context.Context, rootPath, relDir string, entries []Entry) ([]Proposal, error)
}

// Match states stored on a file row.
const (
	StateUnmatched = "unmatched"
	StateMatched   = "matched"
	StateNeedsLook = "needs_look"
	StatePersonal  = "personal"
	StateIgnored   = "ignored"
)

// SkippedLinks describes links excluded from the last whole-folder scan.
type SkippedLinks struct {
	Count       int    `json:"count"`
	Target      string `json:"target"`
	TargetCount int    `json:"targetCount,omitempty"`
	BrokenCount int    `json:"brokenCount,omitempty"`
}

// Root is one owner folder under a Local folders library.
type Root struct {
	generation         int64
	ID                 int64          `json:"id"`
	LibraryID          core.LibraryID `json:"libraryId"`
	Path               string         `json:"path"` // as entered by the owner
	LinkMount          string         `json:"linkMount,omitempty"`
	SkippedLinks       SkippedLinks   `json:"skippedLinks"`
	DeviceID           string         `json:"deviceId,omitempty"`
	Network            bool           `json:"network,omitempty"`
	Online             bool           `json:"online"`
	OfflineReason      string         `json:"offlineReason,omitempty"`
	DirTimesUnreliable bool           `json:"dirTimesUnreliable,omitempty"`
	LastScanStarted    time.Time      `json:"lastScanStarted,omitempty"`
	LastScanFinished   time.Time      `json:"lastScanFinished,omitempty"`
	FileCount          int64          `json:"fileCount"`
	NeedsLookCount     int64          `json:"needsLookCount"`
	UnreadableCount    int64          `json:"unreadableCount"`
	CreatedAt          time.Time      `json:"createdAt"`
	UpdatedAt          time.Time      `json:"updatedAt"`
}

// ScanProgress is a snapshot of an active root job. Matching counts
// folders processed; probing counts files checked.
type ScanProgress struct {
	Phase string `json:"phase"`
	Done  int    `json:"done"`
	Total int    `json:"total"`
}

// File is one stored file row.
type File struct {
	ID              int64
	RootID          int64
	RelPath         string
	DiskRelPath     string
	Dir             string
	Size            int64
	ModTime         time.Time
	Key             FileKey
	Kind            Kind
	Probe           string // raw probe JSON; "" until wave 2 fills it
	MatchState      string
	MatchSource     string
	Confidence      float64
	MatchKind       string
	TitleKey        core.RatingKey
	TMDB            int64
	IMDB            string
	TVDB            int64
	AniDB           int64
	Season          int // -1 when not an episode
	Edition         string
	VersionGroup    string
	ExtraType       string
	ExtraOf         string
	MissingSince    time.Time
	Strikes         int
	Manual          bool
	Unreadable      bool
	probeFailed     bool
	Episodes        []EpisodeRef
	contentSample   string
	indexed         scan.IndexedFile
	identityVersion scan.FileVersion
}

// EpisodeRef is one season/episode a file carries (multi-episode files
// have several).
type EpisodeRef struct {
	Season   int
	Episode  int
	Absolute int
}

// ArrManaged reports whether the last folder listing mapped this file to an Arr record.
func (f File) ArrManaged() bool { return f.indexed.IndexRevision != "" }

// TitleIdentity is a title in the catalogue's own identity terms: the
// rating key when known, else external IDs.
type TitleIdentity struct {
	Key   core.RatingKey
	TMDB  int64
	IMDB  string
	TVDB  int64
	AniDB int64
}

// IdentityFromIDs builds a TitleIdentity from catalogue IDs and media kind
// ("movie" or "episode"/"show"), deriving the rating key from TMDB.
func IdentityFromIDs(ids core.IDs, kind string) TitleIdentity {
	id := TitleIdentity{TMDB: ids.TMDB, IMDB: ids.IMDB, TVDB: ids.TVDB}
	if ids.TMDB > 0 {
		if kind == "movie" {
			id.Key = core.MovieKey(ids.TMDB)
		} else {
			id.Key = core.ShowKey(ids.TMDB)
		}
	}
	return id
}

// NeedsLookItem is one queue row for the owner console.
type NeedsLookItem struct {
	FileID     int64       `json:"fileId"`
	RootID     int64       `json:"rootId"`
	RelPath    string      `json:"relPath"`
	Size       int64       `json:"size"`
	MatchKind  string      `json:"matchKind,omitempty"`
	Source     string      `json:"source,omitempty"`
	Confidence float64     `json:"confidence"`
	Season     *int        `json:"season,omitempty"`
	Episodes   []int       `json:"episodes,omitempty"`
	Candidates []Candidate `json:"candidates"`
}

// PersonalItem is an unmatched file browsed by its folder chain.
type PersonalItem struct {
	FileID          int64            `json:"fileId"`
	RootID          int64            `json:"rootId"`
	LibraryID       core.LibraryID   `json:"libraryId"`
	ParentFolderID  int64            `json:"parentFolderId,omitempty"`
	ParentPath      string           `json:"parentPath,omitempty"`
	RelPath         string           `json:"relPath"`
	FolderChain     []string         `json:"folderChain"`
	Title           string           `json:"title"`
	Size            int64            `json:"size"`
	ModTime         time.Time        `json:"modTime,omitempty"`
	Duration        time.Duration    `json:"duration,omitempty"`
	Version         scan.FileVersion `json:"-"`
	identityVersion scan.FileVersion
}

// Version returns the scanner's evidence for this stored file.
func (f File) Version() scan.FileVersion {
	return scan.FileVersion{Size: f.Size, ModTime: f.ModTime, Key: scan.FileKey(f.Key)}
}

// IdentityVersion keeps release and artwork keys stable after a verified
// move or filesystem metadata change.
func (f File) IdentityVersion() scan.FileVersion {
	if f.identityVersion != (scan.FileVersion{}) {
		return f.identityVersion
	}
	return f.Version()
}

func (it PersonalItem) ArtworkVersion() scan.FileVersion {
	if it.identityVersion != (scan.FileVersion{}) {
		return it.identityVersion
	}
	return it.Version
}

// PersonalFolder is one virtual folder node in a library's personal-items tree.
type PersonalFolder struct {
	ID         int64          `json:"id"`
	LibraryID  core.LibraryID `json:"libraryId"`
	ParentID   int64          `json:"parentId,omitempty"`
	Path       string         `json:"path"`
	ParentPath string         `json:"parentPath,omitempty"`
	Name       string         `json:"name"`
	ChildCount int            `json:"childCount,omitempty"`
}

// PersonalDirectoryPage is one paged slice of a personal folder's subfolders
// followed by its video leaves.
type PersonalDirectoryPage struct {
	Order       []core.RatingKey `json:"-"`
	Folders     []PersonalFolder `json:"folders"`
	Items       []PersonalItem   `json:"items"`
	Total       int              `json:"total"`
	FolderTotal int              `json:"folderTotal"`
	ItemTotal   int              `json:"itemTotal"`
}

// RootHealth is the per-root health row (spec item 10).
type RootHealth struct {
	RootID           int64          `json:"rootId"`
	LibraryID        core.LibraryID `json:"libraryId"`
	Path             string         `json:"path"`
	Online           bool           `json:"online"`
	OfflineReason    string         `json:"offlineReason,omitempty"`
	LastScanStarted  time.Time      `json:"lastScanStarted,omitempty"`
	LastScanFinished time.Time      `json:"lastScanFinished,omitempty"`
	FileCount        int64          `json:"fileCount"`
	NeedsLookCount   int64          `json:"needsLookCount"`
	UnreadableCount  int64          `json:"unreadableCount"`
}

// PreviewCounts is what a folder preview found (spec item 1).
type PreviewCounts struct {
	Movies     int  `json:"movies"`
	Shows      int  `json:"shows"`
	NeedsLook  int  `json:"needsLook"`
	Personal   int  `json:"personal"`
	Unreadable int  `json:"unreadable"`
	Sampled    int  `json:"sampled"`
	Capped     bool `json:"capped"`
}
