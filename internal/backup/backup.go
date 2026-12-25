// Package backup creates integrity-checked, portable snapshots without copying live WAL files.
//
// On SQLite a snapshot holds a VACUUM INTO copy (ether.db). On PostgreSQL,
// where file copies do not apply, it holds a logical dump of every table
// (database.jsonl, see store.ExportLogical) and the manifest records
// dialect "postgres"; a restored dump is imported into an empty database
// on the next start (ImportPending).
package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/encguard"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/updater"
	"github.com/braedonsaunders/ether/internal/vault"
)

func init() {
	store.Register("backup", 1, `CREATE TABLE backup_settings(id INTEGER PRIMARY KEY CHECK(id=1),interval_hours INTEGER NOT NULL DEFAULT 24,retain INTEGER NOT NULL DEFAULT 7,last_run INTEGER NOT NULL DEFAULT 0); INSERT INTO backup_settings(id)VALUES(1);`)
	// Clustered servers: an optional backup directory every node can reach,
	// and a cluster-visible record of which node holds which bundle.
	store.Register("backup", 2, `
ALTER TABLE backup_settings ADD COLUMN shared_dir TEXT NOT NULL DEFAULT '';
CREATE TABLE backup_files(
	node_id TEXT NOT NULL,
	name TEXT NOT NULL,
	node_name TEXT NOT NULL DEFAULT '',
	dir TEXT NOT NULL DEFAULT '',
	shared INTEGER NOT NULL DEFAULT 0,
	size INTEGER NOT NULL DEFAULT 0,
	created INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(node_id, name)
);
CREATE INDEX backup_files_created ON backup_files(created);`)
	store.Register("backup", 3, `ALTER TABLE backup_settings ADD COLUMN skip_onair_media INTEGER NOT NULL DEFAULT 0;`)
	store.Register("backup", 4, `ALTER TABLE backup_settings ADD COLUMN skip_vault INTEGER NOT NULL DEFAULT 0;`)
	store.Register("backup", 5, `ALTER TABLE backup_files ADD COLUMN ether_version TEXT NOT NULL DEFAULT '';`)
}

var ErrInProgress = errors.New("another backup is running")

const maxBundleMetadata int64 = 16 << 20

// LogicalDumpFile is the PostgreSQL bundle's database entry. Left in a data
// directory by a restore, it is imported into the (empty) database at start.
const LogicalDumpFile = "database.jsonl"

type Service struct {
	db              *sql.DB
	configPath, dir string
	version         string
	retain          int
	mu              sync.Mutex
	trackRecent     bool
	recent          *recentDatabaseBackup
	requestMu       sync.Mutex
	requests        int
	requestsDone    chan struct{}
	stopping        bool
	shutdownChanges context.Context
	stopChanges     context.CancelFunc
	// node is set on a clustered server (SetCluster).
	node atomic.Pointer[Node]
	// restoring serialises uploaded restores (Handler).
	restoring sync.Mutex
	// restart restarts the server to apply a requested restore, at once or
	// once nobody is watching (SetRestart).
	restart    func(reason string, whenIdle bool) error
	startFresh func(context.Context) (StartFreshResult, error)
	// media lists and locates On Air asset files (SetOnAirMedia).
	media atomic.Pointer[OnAirMedia]
	// onEvent is an optional non-blocking observer for backup completions and failures.
	onEvent atomic.Pointer[func(BackupEvent)]
}

// BackupEvent describes a completed or failed backup run.
type BackupEvent struct {
	Kind                string // "manual" or "scheduled"
	SizeBytes           int64
	DurationMS          int64
	Destination         string
	Encrypted           bool
	Err                 error
	ConsecutiveFailures int
}

// SetOnEvent installs an optional non-blocking observer notified when manual
// or scheduled backups complete or fail.
func (s *Service) SetOnEvent(fn func(BackupEvent)) {
	if s == nil {
		return
	}
	if fn == nil {
		s.onEvent.Store(nil)
		return
	}
	s.onEvent.Store(&fn)
}

func (s *Service) emitEvent(ev BackupEvent) {
	if s == nil {
		return
	}
	if fn := s.onEvent.Load(); fn != nil && *fn != nil {
		(*fn)(ev)
	}
}

// OnAirMedia is how a bundle finds the On Air asset files whose bytes are
// not in the database.
type OnAirMedia struct {
	// List returns the digests db stores as files (onair.BackupAssets); db
	// is the snapshot copy on SQLite and the live database on PostgreSQL.
	List func(ctx context.Context, db *sql.DB) ([]string, error)
	// Path is the local file holding a digest.
	Path func(digest string) string
}

// SetOnAirMedia makes bundles carry On Air asset files.
func (s *Service) SetOnAirMedia(m OnAirMedia) { s.media.Store(&m) }

// onairEntryPrefix starts each On Air asset entry in a bundle; the rest of
// the name is the asset's sha256, which restore checks the bytes against.
const onairEntryPrefix = "onair-assets/"

// OnAirAssetDir is the data-directory folder of On Air asset files, laid out
// <aa>/<sha256> as internal/onair's blob store keeps them.
var OnAirAssetDir = filepath.Join("onair", "assets")

func onairAssetPath(dataDir, d string) string {
	return filepath.Join(dataDir, OnAirAssetDir, d[:2], d)
}

// SetRestart wires the server restart a guided restore needs.
func (s *Service) SetRestart(fn func(reason string, whenIdle bool) error) { s.restart = fn }

// Node identifies the cluster node a Service runs on.
type Node struct {
	ID, Name string
}

// SetCluster marks the server as clustered: every bundle is recorded in
// the shared database with the node that holds it (so any node lists the
// whole cluster's backups), and the shared backup directory setting is
// honoured. A standalone server never calls it and keeps its bundles in
// its data directory only.
func (s *Service) SetCluster(n Node) { s.node.Store(&n) }

func (s *Service) clusterNode() *Node { return s.node.Load() }

func New(db *sql.DB, configPath, dir string, retain int) *Service {
	if retain < 1 {
		retain = 7
	}
	shutdown, stop := context.WithCancel(context.Background())
	return &Service{
		db: db, configPath: configPath, dir: dir, retain: retain, version: updater.Version,
		shutdownChanges: shutdown, stopChanges: stop,
	}
}

// SetVersion sets the running Ether build version before the service is used.
func (s *Service) SetVersion(version string) { s.version = version }

type Snapshot struct {
	EtherVersion string `json:"etherVersion,omitempty"`
	Name         string `json:"name"`
	// Size is the archive plus the companions referenced by this backup.
	Size    int64     `json:"size"`
	Created time.Time `json:"created"`
	// Clustered servers only: the node that wrote the bundle and holds it
	// (unless Shared), whether it is in the shared backup directory, and
	// Remote when it is on another node's disk (download it there).
	Node   string `json:"node,omitempty"`
	NodeID string `json:"nodeId,omitempty"`
	Shared bool   `json:"shared,omitempty"`
	Remote bool   `json:"remote,omitempty"`
}
type Settings struct {
	SkipVault     bool  `json:"skipVault"`
	IntervalHours int   `json:"intervalHours"`
	Retain        int   `json:"retain"`
	LastRun       int64 `json:"lastRun"`
	// SharedDir (clustered servers) is a directory every node can reach,
	// at the same path, where scheduled and manual backups are written
	// instead of the writing node's data directory. Empty keeps them on
	// the node that made them.
	SharedDir string `json:"sharedDir,omitempty"`
	// SkipOnAirMedia leaves On Air asset files out of scheduled backups.
	// Snapshots taken from the console always carry them.
	SkipOnAirMedia bool `json:"skipOnAirMedia"`
}
type Manifest struct {
	EtherVersion   string            `json:"etherVersion,omitempty"`
	VaultPackCount int               `json:"vaultPackCount,omitempty"`
	Version        int               `json:"version"`
	Created        time.Time         `json:"created"`
	SHA256         map[string]string `json:"sha256"`
	// Dialect is "postgres" for a logical dump; empty means SQLite.
	Dialect string `json:"dialect,omitempty"`
	// LogicalParts means the database size and checksum follow its tar parts.
	LogicalParts bool `json:"logicalParts,omitempty"`
	// OnAirAssets are the On Air asset files in the bundle, each an
	// onair-assets/<digest> entry whose name is its sha256.
	OnAirAssets []string `json:"onairAssets,omitempty"`
	// OnAirSkipped is set when the bundle leaves On Air media out on
	// purpose; OnAirMissing counts files this server no longer had.
	OnAirSkipped bool `json:"onairSkipped,omitempty"`
	OnAirMissing int  `json:"onairMissing,omitempty"`
}

// dbEntry is the bundle entry holding the database for a dialect.
func dbEntry(dialect string) string {
	if dialect == string(store.Postgres) {
		return LogicalDumpFile
	}
	return "ether.db"
}

func validateLogical(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	_, e = store.ValidateLogical(f)
	return e
}

func (s *Service) Settings(ctx context.Context) (Settings, error) {
	var v Settings
	var skip, skipVault int
	e := s.db.QueryRowContext(ctx, `SELECT interval_hours,retain,last_run,shared_dir,skip_onair_media,skip_vault FROM backup_settings WHERE id=1`).Scan(&v.IntervalHours, &v.Retain, &v.LastRun, &v.SharedDir, &skip, &skipVault)
	if errors.Is(e, sql.ErrNoRows) {
		e = errMissingSettings
	}
	if s.clusterNode() == nil {
		v.SharedDir = ""
	}
	v.SkipVault = skipVault != 0
	v.SkipOnAirMedia = skip != 0
	return v, e
}
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
func (s *Service) Configure(ctx context.Context, v Settings) error {
	return s.configure(ctx, v, &v.SharedDir, &v.SkipVault)
}

func (s *Service) configure(ctx context.Context, v Settings, sharedDir *string, skipVault *bool) error {
	if v.IntervalHours < 0 || v.IntervalHours > 8760 || v.Retain < 1 || v.Retain > 365 {
		return errors.New("intervalHours must be 0..8760 and retain 1..365")
	}
	if sharedDir != nil {
		dir := strings.TrimSpace(*sharedDir)
		if dir != "" {
			if !filepath.IsAbs(dir) || len(dir) > 4096 {
				return errors.New("sharedDir must be an absolute path")
			}
			if s.clusterNode() == nil {
				return errors.New("a shared backup directory applies only to clustered servers")
			}
			dir = filepath.Clean(dir)
		}
		sharedDir = &dir
	} else if s.clusterNode() == nil {
		// A restored cluster directory is inactive on a standalone server.
		dir := ""
		sharedDir = &dir
	}
	var vaultSetting *int
	if skipVault != nil {
		skip := boolInt(*skipVault)
		vaultSetting = &skip
	}
	res, err := s.db.ExecContext(ctx, `UPDATE backup_settings SET interval_hours=?,retain=?,shared_dir=COALESCE(?,shared_dir),skip_onair_media=?,skip_vault=COALESCE(?,skip_vault) WHERE id=1`,
		v.IntervalHours, v.Retain, sharedDir, boolInt(v.SkipOnAirMedia), vaultSetting)
	if err := checkSettingsUpdate(res, err); err != nil {
		return err
	}
	return s.ReconcileSnapshots(ctx)
}

var errMissingSettings = errors.New("backup settings are missing")

func checkSettingsUpdate(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return errMissingSettings
	}
	return err
}

// List is this node's own bundles (its data directory's backups).
func (s *Service) List() ([]Snapshot, error) { return listDir(s.dir) }

func listDir(dir string) ([]Snapshot, error) {
	snaps, err := listArchives(dir)
	if err != nil {
		return nil, err
	}
	for i := range snaps {
		// Leave unreadable and older bundles visible without a version label.
		if m, err := archiveManifest(filepath.Join(dir, snaps[i].Name)); err == nil {
			snaps[i].EtherVersion = m.EtherVersion
		}
		if err := snaps[i].includeCompanionSize(dir); err != nil {
			return nil, err
		}
	}
	return snaps, nil
}

func listArchives(dir string) ([]Snapshot, error) {
	entries, e := os.ReadDir(dir)
	if os.IsNotExist(e) {
		return []Snapshot{}, nil
	}
	if e != nil {
		return nil, e
	}
	out := []Snapshot{}
	for _, d := range entries {
		if !d.Type().IsRegular() || !strings.HasPrefix(d.Name(), "ether-") || !strings.HasSuffix(d.Name(), ".tar.gz") {
			continue
		}
		st, e := d.Info()
		if e != nil {
			return nil, e
		}
		out = append(out, Snapshot{Name: d.Name(), Size: st.Size(), Created: st.ModTime().UTC()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out, nil
}
func validateDB(ctx context.Context, path string) error {
	abs, e := filepath.Abs(path)
	if e != nil {
		return e
	}
	// A path is data, not a URI: escape literal ?, # and % before adding
	// the read-only option. Keep drive-letter paths absolute on Windows.
	uriPath := filepath.ToSlash(abs)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	u := url.URL{Scheme: "file", Path: uriPath, RawQuery: "mode=ro"}
	db, e := sql.Open("sqlite", u.String())
	if e != nil {
		return e
	}
	defer db.Close()
	var status string
	if e = db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&status); e != nil {
		return e
	}
	if status != "ok" {
		return fmt.Errorf("SQLite integrity check: %s", status)
	}
	var n int
	if e = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&n); e != nil {
		return errors.New("bundle is not an Ether database")
	}
	return nil
}
func validateConfig(b []byte) error {
	var c map[string]json.RawMessage
	if e := json.Unmarshal(b, &c); e != nil {
		return e
	}
	if c == nil || c["server"] == nil {
		return errors.New("bundle config has no server settings")
	}
	return nil
}

// validateDebridPolicy reads kinds from either plain or sealed settings.
func validateDebridPolicy(raw []byte) error {
	policy, _, err := operatorpolicy.Load()
	if err != nil || policy.DebridKinds() == nil {
		return err
	}
	var imported struct {
		Debrid struct {
			Providers []struct {
				Kind string `json:"kind"`
			} `json:"providers"`
		} `json:"debrid"`
	}
	if err := json.Unmarshal(raw, &imported); err != nil {
		return err
	}
	for i, provider := range imported.Debrid.Providers {
		if !policy.AllowsDebridKind(provider.Kind) {
			return &config.DebridKindPolicyError{Index: i, Kind: provider.Kind}
		}
	}
	return nil
}

func hashFileContext(ctx context.Context, path string) (string, error) {
	f, e := os.Open(path)
	if e != nil {
		return "", e
	}
	defer f.Close()
	return hashReader(snapshotReader{ctx: ctx, reader: f})
}

func hashReader(r io.Reader) (string, error) {
	h := sha256.New()
	if _, e := io.Copy(h, r); e != nil {
		return "", e
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// snapshotReader checks for shutdown between bounded reads. A system call
// already in progress must return before the backup can release the file.
type snapshotReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r snapshotReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// BeginShutdown stops admission, cancels database-change snapshots and
// returns a signal for all admitted requests to finish cleaning up.
func (s *Service) BeginShutdown() <-chan struct{} {
	if s == nil {
		return nil
	}
	s.requestMu.Lock()
	defer s.requestMu.Unlock()
	s.stopping = true
	s.stopChanges()
	return s.requestsDone
}

// Create takes a snapshot with everything, On Air media included.
func (s *Service) Create(ctx context.Context) (Snapshot, error) {
	return s.create(ctx, false, nil)
}

// CreateForDatabaseChange takes a complete backup or reports that another
// backup already owns the writer instead of waiting while playback is drained.
// accept records the database change before a reused backup releases its
// SQLite writer fence. It must do no work on the database or HTTP response.
func (s *Service) CreateForDatabaseChange(ctx context.Context, accept func()) (Snapshot, error) {
	return s.create(ctx, true, accept)
}

func (s *Service) beginRequestedBackup(ctx context.Context, forChange bool) (context.Context, func(), error) {
	s.requestMu.Lock()
	if s.stopping {
		s.requestMu.Unlock()
		return nil, nil, errBackupStopping
	}
	if s.requests == 0 {
		s.requestsDone = make(chan struct{})
	}
	s.requests++
	s.requestMu.Unlock()
	var finishChange func()
	if forChange {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.WithoutCancel(ctx))
		stop := context.AfterFunc(s.shutdownChanges, cancel)
		finishChange = func() {
			stop()
			cancel()
		}
	}
	return ctx, func() {
		if finishChange != nil {
			finishChange()
		}
		s.requestMu.Lock()
		defer s.requestMu.Unlock()
		s.requests--
		if s.requests == 0 {
			close(s.requestsDone)
			s.requestsDone = nil
		}
	}, nil
}

// Serialise the short acceptance step with shutdown. Once acceptance
// starts, shutdown must not cancel its SQLite fence before it finishes.
func (s *Service) acceptDatabaseChange(accept func()) bool {
	s.requestMu.Lock()
	defer s.requestMu.Unlock()
	if s.stopping {
		return false
	}
	if accept != nil {
		accept()
	}
	return true
}

func (s *Service) create(ctx context.Context, forChange bool, accept func()) (Snapshot, error) {
	ctx, done, err := s.beginRequestedBackup(ctx, forChange)
	if err != nil {
		return Snapshot{}, err
	}
	defer done()
	started := time.Now()
	snap, dest, encrypted, reused, err := s.createDetailed(ctx, forChange, accept)
	if reused || errors.Is(err, ErrInProgress) {
		return snap, err
	}
	durMS := max(time.Since(started).Milliseconds(), int64(0))
	if err != nil {
		s.emitEvent(BackupEvent{
			Kind:                "manual",
			DurationMS:          durMS,
			Destination:         dest,
			Encrypted:           encrypted,
			Err:                 err,
			ConsecutiveFailures: 1,
		})
		return snap, err
	}
	s.emitEvent(BackupEvent{
		Kind:        "manual",
		SizeBytes:   snap.Size,
		DurationMS:  durMS,
		Destination: dest,
		Encrypted:   encrypted,
	})
	return snap, nil
}

func (s *Service) createDetailed(ctx context.Context, forChange bool, accept func()) (Snapshot, string, bool, bool, error) {
	if forChange {
		if !s.mu.TryLock() {
			return Snapshot{}, "", false, false, ErrInProgress
		}
	} else {
		s.mu.Lock()
	}
	defer s.mu.Unlock()
	if forChange {
		if snap, ok := s.reusableDatabaseBackup(ctx, accept); ok {
			return snap, "", false, true, nil
		}
	}
	settings, err := s.Settings(ctx)
	if err != nil {
		return Snapshot{}, "", false, false, err
	}
	if forChange {
		settings.SkipVault = false
	}
	snap, dir, encrypted, err := s.createDetailedLocked(ctx, true, settings)
	if err == nil && forChange && !s.acceptDatabaseChange(accept) {
		err = context.Canceled
	}
	return snap, dir, encrypted, false, err
}

func (s *Service) createDetailedLocked(ctx context.Context, withMedia bool, settings Settings) (Snapshot, string, bool, error) {
	dir, shared := s.dir, false
	node := s.clusterNode()
	if node != nil && settings.SharedDir != "" {
		dir, shared = settings.SharedDir, true
	}
	encrypted := false
	if _, keyErr := os.Stat(filepath.Join(filepath.Dir(s.configPath), config.CredentialKeyFile)); keyErr == nil {
		encrypted = true
	}
	snap, err := s.createLocked(ctx, withMedia, settings, dir, shared, node)
	dest := dir
	if err == nil && snap.Name != "" {
		dest = filepath.Join(dir, snap.Name)
	}
	return snap, dest, encrypted, err
}

func (s *Service) createLocked(ctx context.Context, withMedia bool, settings Settings, dir string, shared bool, node *Node) (Snapshot, error) {
	var out Snapshot
	observation := s.observeDatabaseBackup(ctx, withMedia && !settings.SkipVault, node == nil)
	if observation != nil {
		defer func() {
			if observation != nil {
				_ = observation.conn.Close()
			}
		}()
	}
	if e := os.MkdirAll(dir, 0700); e != nil {
		return out, e
	}
	space := stageSpace{ctx: ctx, path: dir, operation: "create this backup"}
	if e := space.check(0); e != nil {
		return out, e
	}
	stage, cleanup, e := s.makeSnapshotStage(dir, shared)
	if e != nil {
		return out, e
	}
	defer cleanup()
	conf, e := os.ReadFile(s.configPath)
	if e != nil {
		return out, e
	}
	if int64(len(conf)) > maxBundleMetadata {
		return out, errors.New("backup settings are too large")
	}
	if e = validateConfig(conf); e != nil {
		return out, e
	}
	if e = space.check(int64(len(conf))); e != nil {
		return out, e
	}
	if e = os.WriteFile(filepath.Join(stage, "config.json"), conf, 0600); e != nil {
		return out, e
	}
	dialect := ""
	if store.DialectOf(s.db) == store.Postgres {
		dialect = string(store.Postgres)
	}
	var unpin func()
	if !settings.SkipVault {
		release, e := vault.PinPacks(ctx, s.db)
		if e != nil {
			return out, e
		}
		unpin = sync.OnceFunc(release)
		defer unpin()
	}
	dbPath := filepath.Join(stage, dbEntry(dialect))
	names := []string{"config.json"}
	var writeLogical func(context.Context, io.Writer) error
	var closeLogical func()
	if dialect != "" {
		// Pin the database view before copying the vault packs it references.
		// A pack append can land while the files are being copied.
		writeLogical, closeLogical, e = store.PrepareLogicalExport(ctx, s.db)
		if e != nil {
			return out, fmt.Errorf("could not read the database for backup: %w", e)
		}
		closeLogical = sync.OnceFunc(closeLogical)
		defer closeLogical()
	} else {
		names = append(names, "ether.db")
		// SQLite writes the VACUUM output itself, so reserve space for the
		// current database before starting the copy.
		var dbBytes int64
		e = s.db.QueryRowContext(ctx, `SELECT page_count * page_size FROM pragma_page_count(), pragma_page_size()`).Scan(&dbBytes)
		if e != nil {
			return out, e
		}
		if e = space.check(dbBytes); e != nil {
			return out, fmt.Errorf("could not make a copy of the database (%d bytes): %w", dbBytes, e)
		}
		endRead := store.BeginLongRead(s.db, store.BackupRead)
		_, e = s.db.ExecContext(ctx, `VACUUM INTO '`+strings.ReplaceAll(dbPath, "'", "''")+`'`)
		endRead()
		if e != nil {
			return out, fmt.Errorf("could not make a copy of the database (%d bytes): %w", dbBytes, e)
		}
		if e = space.check(0); e != nil {
			return out, e
		}
		if e = validateDB(ctx, dbPath); e != nil {
			return out, e
		}
	}
	hasKey := false
	if key, keyErr := os.ReadFile(filepath.Join(filepath.Dir(s.configPath), config.CredentialKeyFile)); keyErr == nil {
		if len(key) != 32 {
			return out, errors.New("invalid credential key")
		}
		if e = os.WriteFile(filepath.Join(stage, config.CredentialKeyFile), key, 0600); e != nil {
			return out, e
		}
		names = append(names, config.CredentialKeyFile)
		hasKey = true
	} else if !os.IsNotExist(keyErr) {
		return out, keyErr
	} else if strings.Contains(string(conf), sealedPrefix) {
		return out, errors.New("encrypted config has no credential key")
	}
	manifest := Manifest{Version: 1, EtherVersion: s.version, Created: time.Now().UTC(), SHA256: map[string]string{}, Dialect: dialect, LogicalParts: dialect != ""}
	if hasKey {
		manifest.Version = 2
	}
	media, e := s.onairMedia(ctx, dbPath, dialect, withMedia, &manifest)
	if e != nil {
		return out, e
	}
	defer closeMedia(media)
	for _, name := range names {
		path := filepath.Join(stage, name)
		h, e := hashFileContext(ctx, path)
		if e != nil {
			return out, e
		}
		manifest.SHA256[name] = h
	}
	if !settings.SkipVault {
		root, e := packRoot(conf, filepath.Dir(s.configPath))
		if e != nil {
			return out, e
		}
		index, e := os.OpenFile(filepath.Join(stage, packIndex), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if e != nil {
			return out, e
		}
		count, e := snapshotPacks(ctx, root, filepath.Join(stage, "packs"), dir, shared, index, &space)
		closeErr := index.Close()
		if e != nil {
			return out, e
		}
		if closeErr != nil {
			return out, closeErr
		}
		unpin()
		manifest.VaultPackCount = count
	}
	entries := []string{"manifest.json"}
	if manifest.VaultPackCount > 0 {
		entries = append(entries, packIndex)
	}
	b, e := json.Marshal(manifest)
	if e != nil {
		return out, e
	}
	if int64(len(b)) > maxBundleMetadata {
		return out, errors.New("backup has too many files to list")
	}
	if e = space.check(int64(len(b))); e != nil {
		return out, e
	}
	if e = os.WriteFile(filepath.Join(stage, "manifest.json"), b, 0600); e != nil {
		return out, e
	}
	name := "ether-" + manifest.Created.Format("20060102T150405.000000000Z")
	version := strings.Map(func(r rune) rune {
		switch {
		case r >= '0' && r <= '9', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r == '.', r == '-':
			return r
		default:
			return -1
		}
	}, manifest.EtherVersion)
	if version != "" {
		name += "-v" + version
	}
	name += ".tar.gz"
	temp := filepath.Join(stage, "bundle")
	f, e := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return out, e
	}
	gz := gzip.NewWriter(space.writer(f))
	tw := tar.NewWriter(gz)
	for _, name := range append(entries, names...) {
		path := filepath.Join(stage, name)
		st, se := os.Stat(path)
		if se != nil {
			e = se
			break
		}
		if e = tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: st.Size(), ModTime: manifest.Created}); e != nil {
			break
		}
		src, se := os.Open(path)
		if se != nil {
			e = se
			break
		}
		_, e = io.CopyN(tw, snapshotReader{ctx: ctx, reader: src}, st.Size())
		src.Close()
		if e != nil {
			e = fmt.Errorf("could not add %s to the backup (%d bytes): %w", name, st.Size(), e)
			break
		}
	}
	if e == nil && manifest.LogicalParts {
		e = writeLogicalBundle(ctx, writeLogical, tw, manifest.Created)
		closeLogical()
	}
	if e == nil {
		e = writeMedia(ctx, tw, media, manifest.Created)
	}
	for _, ce := range []error{tw.Close(), gz.Close()} {
		if e == nil {
			e = ce
		}
	}
	if e == nil {
		e = ctx.Err()
	}
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e == nil {
		e = closeErr
	}
	if e != nil {
		if info, statErr := os.Stat(temp); statErr == nil {
			e = fmt.Errorf("could not finish the backup file (%d bytes written): %w", info.Size(), e)
		}
		return out, e
	}
	if e = space.check(0); e != nil {
		return out, e
	}
	// Keep the shared directory stable from the first rename through
	// retention and record reconciliation. Staging and archive creation
	// above can run on different nodes without owning this lock.
	var unlockPublication func()
	if shared && store.DialectOf(s.db) == store.Postgres {
		// A canceled transaction could release its lock while a filesystem
		// operation is still returning. Hold the session through cleanup.
		unlockPublication, e = store.SessionLock(ctx, s.db, backupLocationLock(*node, dir, shared))
		if e != nil {
			return out, e
		}
		defer unlockPublication()
	}
	target := filepath.Join(dir, name)
	if manifest.VaultPackCount > 0 {
		if e = os.WriteFile(filepath.Join(stage, snapshotCompanion), []byte(name), 0600); e != nil {
			return out, e
		}
		if e = os.Rename(filepath.Join(stage, "packs"), target+".packs"); e != nil {
			return out, e
		}
	}
	if e = os.Rename(temp, target); e != nil {
		if manifest.VaultPackCount > 0 {
			_ = os.RemoveAll(target + ".packs")
		}
		return out, e
	}
	// From this point the complete archive and companions are published.
	// A shutdown during housekeeping leaves the archive available.
	if e = ctx.Err(); e != nil {
		return out, e
	}
	retain := settings.Retain
	if retain < 1 {
		retain = s.retain
	}
	snaps, e := listArchives(dir)
	if e != nil {
		return out, e
	}
	if len(snaps) > 0 && snaps[0].Name > name {
		slog.Warn("backup: an older snapshot has a later timestamp than the new snapshot", "snapshot", snaps[0].Name)
	}
	remaining := max(retain-1, 0)
	for _, snap := range snaps {
		if e = ctx.Err(); e != nil {
			return out, e
		}
		if snap.Name == name {
			out = snap
			out.EtherVersion = manifest.EtherVersion
			if e := out.includeCompanionSize(dir); e != nil {
				return out, e
			}
			continue
		}
		if remaining > 0 {
			remaining--
			continue
		}
		if e = os.Remove(filepath.Join(dir, snap.Name)); e != nil && (!shared || !errors.Is(e, os.ErrNotExist)) {
			return out, e
		}
		if e = os.RemoveAll(filepath.Join(dir, snap.Name+".packs")); e != nil {
			return out, e
		}
	}
	var publication *sql.Tx
	noteTime := s.db.ExecContext
	if unlockPublication != nil {
		publication, e = s.db.BeginTx(ctx, nil)
		if e != nil {
			return out, e
		}
		defer publication.Rollback()
		noteTime = publication.ExecContext
	} else if observation != nil {
		// Updating this bookkeeping field on the observer connection
		// avoids invalidating the snapshot for its own last-run update.
		noteTime = observation.conn.ExecContext
	}
	res, e := noteTime(ctx, `UPDATE backup_settings SET last_run=? WHERE id=1`, manifest.Created.Unix())
	if e = checkSettingsUpdate(res, e); e != nil {
		return out, e
	}
	if node != nil {
		// Record the exact destination used for this job, even if a
		// different cluster node changed the shared-directory setting.
		if publication != nil {
			if e = recordBackupFiles(ctx, publication, *node, dir, shared); e == nil {
				e = publication.Commit()
			}
		} else {
			e = s.record(ctx, *node, dir, shared)
		}
		if e != nil {
			return out, e
		}
		out.Node, out.NodeID, out.Shared = node.Name, node.ID, shared
	}
	if observation != nil {
		s.rememberDatabaseBackup(observation, out, target, manifest)
		observation = nil
	}
	return out, nil
}

// mediaFile is one On Air asset file a bundle carries, held open from the
// listing so a delete that lands meanwhile cannot take it away.
type mediaFile struct {
	digest string
	f      *os.File
	size   int64
}

// onairMedia opens the On Air asset files the snapshot's database stores
// outside itself and lists them in the manifest. A file this server no
// longer has is counted, not fatal: the backup still holds everything else.
func (s *Service) onairMedia(ctx context.Context, dbPath, dialect string, withMedia bool, m *Manifest) ([]mediaFile, error) {
	src := s.media.Load()
	if src == nil {
		return nil, nil
	}
	if !withMedia {
		m.OnAirSkipped = true
		return nil, nil
	}
	db := s.db
	if dialect == "" {
		copyDB, e := openReadOnly(dbPath)
		if e != nil {
			return nil, e
		}
		defer copyDB.Close()
		db = copyDB
	}
	digests, e := src.List(ctx, db)
	if e != nil {
		return nil, fmt.Errorf("list On Air media: %w", e)
	}
	var out []mediaFile
	seen := make(map[string]bool, len(digests))
	for _, d := range digests {
		if err := ctx.Err(); err != nil {
			closeMedia(out)
			return nil, err
		}
		if !validDigest(d) || seen[d] {
			closeMedia(out)
			return nil, errors.New("invalid On Air media list")
		}
		seen[d] = true
		path := src.Path(d)
		st, e := os.Stat(path)
		if e == nil && !st.Mode().IsRegular() {
			e = errors.New("expected a regular file")
		}
		var f *os.File
		if e == nil {
			f, e = os.Open(path)
		}
		if errors.Is(e, os.ErrNotExist) {
			m.OnAirMissing++
			continue
		}
		if e != nil {
			closeMedia(out)
			slog.Warn("backup: could not read On Air media", "error", e)
			return nil, errors.New("could not read an On Air media file")
		}
		out = append(out, mediaFile{digest: d, f: f, size: st.Size()})
		m.OnAirAssets = append(m.OnAirAssets, d)
	}
	if m.OnAirMissing > 0 {
		slog.Warn("backup: some On Air media files are missing on this server and are not in the bundle", "missing", m.OnAirMissing)
	}
	return out, nil
}

func closeMedia(media []mediaFile) {
	for _, m := range media {
		m.f.Close()
	}
}

func writeMedia(ctx context.Context, tw *tar.Writer, media []mediaFile, created time.Time) error {
	for _, m := range media {
		if e := tw.WriteHeader(&tar.Header{Name: onairEntryPrefix + m.digest, Mode: 0600, Size: m.size, ModTime: created}); e != nil {
			return e
		}
		h := sha256.New()
		if _, e := io.CopyN(io.MultiWriter(tw, h), snapshotReader{ctx: ctx, reader: m.f}, m.size); e != nil {
			return fmt.Errorf("could not copy an On Air media file (%d bytes): %w", m.size, e)
		}
		if hex.EncodeToString(h.Sum(nil)) != m.digest {
			return fmt.Errorf("an On Air media file (%d bytes) is damaged", m.size)
		}
	}
	return nil
}

func openReadOnly(path string) (*sql.DB, error) {
	abs, e := filepath.Abs(path)
	if e != nil {
		return nil, e
	}
	uriPath := filepath.ToSlash(abs)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	u := url.URL{Scheme: "file", Path: uriPath, RawQuery: "mode=ro"}
	return sql.Open("sqlite", u.String())
}

// sealedPrefix starts every value sealed with the credential key, in
// config.json and in database columns, whatever its format version.
const sealedPrefix = "ether-sealed:"

// fileContains reports whether the file at path contains needle, reading
// it as a stream.
func fileContains(path, needle string) (bool, error) {
	f, e := os.Open(path)
	if e != nil {
		return false, e
	}
	defer f.Close()
	buf := make([]byte, 1<<20)
	carry := 0
	for {
		n, e := f.Read(buf[carry:])
		if strings.Contains(string(buf[:carry+n]), needle) {
			return true, nil
		}
		if e == io.EOF {
			return false, nil
		}
		if e != nil {
			return false, e
		}
		// Keep a needle-length tail so a match across reads is found.
		keep := min(len(needle)-1, carry+n)
		copy(buf, buf[carry+n-keep:carry+n])
		carry = keep
	}
}

// RestoreBundle validates all content before atomically installing into a new directory.
// It deliberately refuses existing destinations and never replaces a running database.
func RestoreBundle(ctx context.Context, r io.Reader, destination string) error {
	return restore(ctx, r, destination, nil)
}

// RestoreEncrypted is RestoreBundle for a password-encrypted bundle
// (NewEncryptWriter). Nothing is installed unless the whole file
// authenticates, including its final chunk and the absence of anything
// after it.
func RestoreEncrypted(ctx context.Context, r io.Reader, password, destination string) error {
	if _, e := os.Lstat(destination); e == nil {
		return errors.New("restore destination already exists")
	}
	dec, e := NewDecryptReader(r, password)
	if e != nil {
		return e
	}
	return restore(ctx, dec, destination, func() error {
		_, e := io.Copy(io.Discard, dec)
		return e
	})
}

// restore validates a plaintext bundle from r into a staging directory and
// renames it to destination. finish, when set, runs before the rename and
// must succeed for anything to be installed.
func restore(ctx context.Context, r io.Reader, destination string, finish func() error) error {
	if _, e := os.Lstat(destination); e == nil {
		return errors.New("restore destination already exists")
	} else if !os.IsNotExist(e) {
		return e
	}
	parent := filepath.Dir(destination)
	if e := os.MkdirAll(parent, 0700); e != nil {
		return e
	}
	space := stageSpace{path: parent, operation: "restore this backup"}
	if e := space.check(0); e != nil {
		return e
	}
	stage, e := os.MkdirTemp(parent, ".restore-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(stage)
	input := r
	report, _ := ctx.Value(checkProgressKey{}).(func(int64, int64))
	if f, ok := r.(*os.File); ok && report != nil {
		if info, err := f.Stat(); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			report(0, info.Size())
			input = &progressReader{Reader: r, total: info.Size(), report: report}
		}
	}
	gz, e := gzip.NewReader(input)
	if e != nil {
		return e
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	seen := map[string]bool{}
	var m Manifest
	digests := map[string]string{}
	packCount := 0
	media := map[string]bool{}
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return e
		}
		if e := ctx.Err(); e != nil {
			return e
		}
		if h.Name == packIndex {
			f, ok := r.(*os.File)
			if !ok || h.Typeflag != tar.TypeReg || packCount != 0 || m.VaultPackCount == 0 {
				return errors.New("invalid vault manifest")
			}
			if e = restoreLocalPacks(ctx, tr, f.Name(), stage, m.VaultPackCount, &space); e != nil {
				return e
			}
			packCount = m.VaultPackCount
			continue
		}
		if strings.HasPrefix(h.Name, packPrefix) {
			if packCount >= m.VaultPackCount {
				return errors.New("invalid vault pack entry")
			}
			if e = extractPack(tr, h, stage, &space); e != nil {
				return e
			}
			packCount++
			continue
		}
		if d, ok := strings.CutPrefix(h.Name, onairEntryPrefix); ok {
			if h.Typeflag != tar.TypeReg || !validDigest(d) || media[d] || h.Size < 0 {
				return errors.New("invalid or unsafe bundle entry")
			}
			media[d] = true
			if e = extractMedia(tr, filepath.Join(stage, OnAirAssetDir), d, h.Size, &space); e != nil {
				return e
			}
			continue
		}
		if h.Name == logicalPart {
			if !m.LogicalParts || m.Dialect != string(store.Postgres) || seen[LogicalDumpFile] {
				return errors.New("unexpected database part in backup")
			}
			if e := extractLogicalBundle(ctx, tr, h, filepath.Join(stage, LogicalDumpFile), &space); e != nil {
				return e
			}
			seen[LogicalDumpFile] = true
			continue
		}
		isDB := h.Name == "ether.db" || h.Name == LogicalDumpFile
		if h.Typeflag != tar.TypeReg || (h.Name != "manifest.json" && h.Name != "config.json" && !isDB && h.Name != config.CredentialKeyFile) || seen[h.Name] || h.Size < 0 {
			return errors.New("invalid or unsafe bundle entry")
		}
		if m.LogicalParts && isDB {
			return errors.New("unexpected database file in backup")
		}
		if !isDB && h.Size > maxBundleMetadata {
			return errors.New("bundle metadata too large")
		}
		seen[h.Name] = true
		if e = space.check(h.Size); e != nil {
			return e
		}
		f, e := os.OpenFile(filepath.Join(stage, h.Name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return e
		}
		dst := space.writer(f)
		if h.Name == "manifest.json" {
			e = decodeManifest(h, io.TeeReader(tr, dst), &m)
		} else {
			hash := sha256.New()
			_, e = io.CopyN(io.MultiWriter(dst, hash), tr, h.Size)
			digests[h.Name] = hex.EncodeToString(hash.Sum(nil))
		}
		ce := f.Close()
		if e != nil {
			return e
		}
		if ce != nil {
			return ce
		}
	}
	tail, te := io.ReadAll(io.LimitReader(gz, (1<<20)+1))
	if te != nil {
		return te
	}
	if len(tail) > 1<<20 || strings.Trim(string(tail), "\x00") != "" {
		return errors.New("unexpected trailing bundle content")
	}
	if report != nil {
		report(0, 0)
	}
	if len(seen) != 3 && len(seen) != 4 {
		return errors.New("incomplete backup bundle")
	}
	if m.Dialect != "" && m.Dialect != string(store.Postgres) {
		return errors.New("unsupported backup manifest")
	}
	names := []string{"config.json", dbEntry(m.Dialect)}
	if m.Version == 2 {
		names = append(names, config.CredentialKeyFile)
	}
	hashCount := len(names)
	if m.LogicalParts {
		if m.Dialect != string(store.Postgres) || !seen[LogicalDumpFile] {
			return errors.New("incomplete database backup")
		}
		hashCount--
	}
	if (m.Version != 1 && m.Version != 2) || len(m.SHA256) != hashCount || len(seen) != len(names)+1 {
		return errors.New("unsupported backup manifest")
	}
	if packCount != m.VaultPackCount {
		return errMissingVaultPack
	}
	if len(m.OnAirAssets) != len(media) {
		return errors.New("backup bundle On Air media does not match its manifest")
	}
	for _, d := range m.OnAirAssets {
		if !media[d] {
			return errors.New("backup bundle On Air media does not match its manifest")
		}
	}
	for _, name := range names {
		if m.LogicalParts && name == LogicalDumpFile {
			continue // checked against the trailer during extraction
		}
		if sum, ok := digests[name]; !ok || sum != m.SHA256[name] {
			return fmt.Errorf("checksum mismatch for %s", name)
		}
	}
	raw, e := os.ReadFile(filepath.Join(stage, "config.json"))
	if e != nil {
		return e
	}
	if e = validateConfig(raw); e != nil {
		return e
	}
	if e = validateDebridPolicy(raw); e != nil {
		return e
	}
	hasKey := m.Version == 2
	if strings.Contains(string(raw), sealedPrefix) {
		if !hasKey {
			return errors.New("bundle has encrypted settings but no credential key")
		}
		if _, e = config.Read(stage); e != nil {
			return e
		}
	}
	dbPath := filepath.Join(stage, dbEntry(m.Dialect))
	if m.Dialect != "" {
		e = validateLogical(dbPath)
	} else {
		e = validateDB(ctx, dbPath)
	}
	if e != nil {
		return e
	}
	if !hasKey {
		// Sealed database columns are unreadable without the key.
		sealed, e := fileContains(dbPath, sealedPrefix)
		if e != nil {
			return e
		}
		if sealed {
			return errors.New("bundle has encrypted data but no credential key")
		}
	}
	if finish != nil {
		if e = finish(); e != nil {
			return e
		}
	}
	if e = ctx.Err(); e != nil {
		return e
	}
	if e = space.check(0); e != nil {
		return e
	}
	return os.Rename(stage, destination)
}

func validDigest(d string) bool {
	if len(d) != 64 {
		return false
	}
	for _, c := range d {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// extractMedia writes one On Air asset entry to dir/<aa>/<digest>, checking
// the bytes hash to the name they are stored under.
func extractMedia(r io.Reader, dir, d string, size int64, space *stageSpace) error {
	if e := space.check(size); e != nil {
		return e
	}
	if e := os.MkdirAll(filepath.Join(dir, d[:2]), 0o700); e != nil {
		return e
	}
	f, e := os.OpenFile(filepath.Join(dir, d[:2], d), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if e != nil {
		return e
	}
	h := sha256.New()
	_, e = io.CopyN(io.MultiWriter(space.writer(f), h), r, size)
	if ce := f.Close(); e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	if hex.EncodeToString(h.Sum(nil)) != d {
		return fmt.Errorf("On Air media %s does not match its name", d)
	}
	return nil
}

// Run takes scheduled backups until ctx ends. onResult hears every
// scheduled attempt: its error, or nil once one succeeds. A failing backup
// is retried with backoff (15 minutes, doubling, at most the interval), not
// every minute.
func (s *Service) Run(ctx context.Context, onResult func(error)) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	var r retryState
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if attempted, e := s.runScheduled(ctx, time.Now(), &r); attempted && onResult != nil {
				onResult(e)
			}
		}
	}
}

// ScheduledAttempts keeps the backup retry backoff across window checks.
type ScheduledAttempts struct{ retry retryState }

// RunScheduled performs an attempt if a backup is due and reports when to
// retry after failure. Interrupted attempts leave the backoff alone.
func (s *Service) RunScheduled(ctx context.Context, now time.Time, attempts *ScheduledAttempts) (time.Time, error) {
	_, err := s.runScheduled(ctx, now, &attempts.retry)
	return attempts.retry.next, err
}

var ErrScheduledDeferred = errors.New("scheduled backup deferred until the SQLite upgrade finishes")

// ScheduledDeferred keeps a routine copy behind a progressing upgrade. A
// stalled upgrade can take a due backup in its normal window. An upgrade
// turn that retries then waits for the backup's read to end.
func (s *Service) ScheduledDeferred(ctx context.Context) bool {
	return scheduledUpgradeDeferred(store.OnlineUpgrade(ctx, s.db))
}

func scheduledUpgradeDeferred(u store.OnlineUpgradeStatus) bool {
	if u.Snapshot || u.WaitingRead != "" {
		return true
	}
	blocked := len(u.Failed) > 0 || u.QueueIdle || u.WALHeld
	allowStalled := u.Stalled >= 24*time.Hour || (u.Stalled > 0 && blocked)
	return u.Pending() && !allowStalled
}

// retryState spaces out attempts after scheduled backups fail.
type retryState struct {
	failures int
	next     time.Time
}

const firstBackupRetry = 15 * time.Minute

// tryScheduled checks the current policy under the same lock as creation.
// A zero interval means no attempt was needed.
func (s *Service) tryScheduled(ctx context.Context, now time.Time) (Snapshot, string, bool, time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, err := s.Settings(ctx)
	if err != nil {
		return Snapshot{}, "", false, 24 * time.Hour, err
	}
	interval := time.Duration(v.IntervalHours) * time.Hour
	if v.IntervalHours <= 0 || !schedule.Due(now, time.Unix(v.LastRun, 0), interval) {
		return Snapshot{}, "", false, 0, nil
	}
	if s.ScheduledDeferred(ctx) {
		return Snapshot{}, "", false, 0, ErrScheduledDeferred
	}
	snap, dest, encrypted, err := s.createDetailedLocked(ctx, !v.SkipOnAirMedia, v)
	return snap, dest, encrypted, interval, err
}

// runScheduled takes a backup if one is due and reports whether it tried.
func (s *Service) runScheduled(ctx context.Context, now time.Time, r *retryState) (bool, error) {
	if now.Before(r.next) {
		return false, nil
	}
	started := time.Now()
	snap, dest, encrypted, limit, e := s.tryScheduled(ctx, now)
	if limit == 0 {
		return false, e
	}
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	durMS := max(time.Since(started).Milliseconds(), int64(0))
	if e == nil {
		*r = retryState{}
		s.emitEvent(BackupEvent{
			Kind:        "scheduled",
			SizeBytes:   snap.Size,
			DurationMS:  durMS,
			Destination: dest,
			Encrypted:   encrypted,
		})
		return true, nil
	}
	wait := firstBackupRetry << min(r.failures, 8)
	if wait > limit {
		wait = limit
	}
	r.failures++
	r.next = now.Add(wait)
	s.emitEvent(BackupEvent{
		Kind:                "scheduled",
		DurationMS:          durMS,
		Destination:         dest,
		Encrypted:           encrypted,
		Err:                 e,
		ConsecutiveFailures: r.failures,
	})
	return true, e
}

// FilesystemWarning detects the mount containing dataDir on Linux and macOS.
func FilesystemWarning(ctx context.Context, dataDir string) string {
	out, e := encguard.Guard(exec.CommandContext(ctx, "mount")).Output()
	if e != nil {
		return ""
	}
	abs, e := filepath.Abs(dataDir)
	if e != nil {
		return ""
	}
	bestLen := 0
	kind := ""
	for _, line := range strings.Split(string(out), "\n") {
		parts := strings.SplitN(line, " on ", 2)
		if len(parts) != 2 {
			continue
		}
		rest := parts[1]
		cut := strings.Index(rest, " type ")
		mount := ""
		typ := ""
		if cut >= 0 {
			mount = rest[:cut]
			typ = strings.Fields(rest[cut+6:])[0]
		} else if cut = strings.Index(rest, " ("); cut >= 0 {
			mount = rest[:cut]
			typ = strings.Trim(strings.Split(rest[cut+2:], ",")[0], ") ")
		}
		mount = strings.ReplaceAll(mount, `\040`, " ")
		if mount != "" && (abs == mount || strings.HasPrefix(abs, strings.TrimRight(mount, "/")+"/")) && len(mount) > bestLen {
			bestLen = len(mount)
			kind = strings.ToLower(typ)
		}
	}
	if strings.Contains(kind, "nfs") || strings.Contains(kind, "smb") || strings.Contains(kind, "cifs") {
		return "Data directory is on " + kind + "; keep the live SQLite database on a local filesystem and copy backup bundles to network storage."
	}
	return ""
}

// ImportPending imports a restored logical dump (LogicalDumpFile in
// dataDir) into db, which must be freshly migrated and empty, then renames
// the dump. If renaming fails after commit, retry only retires the dump.
// It reports whether the dump was committed.
func ImportPending(ctx context.Context, db *sql.DB, dataDir string) (bool, error) {
	path := filepath.Join(dataDir, LogicalDumpFile)
	f, e := os.Open(path)
	if os.IsNotExist(e) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	digest, e := hashReader(f)
	if e == nil {
		_, e = f.Seek(0, io.SeekStart)
	}
	if e == nil {
		var input io.Reader = f
		if info, err := f.Stat(); err == nil && info.Size() > 0 && int64(int(info.Size())) == info.Size() {
			store.WorkProgress(ctx, "restore_read", 0, int(info.Size()))
			input = &progressReader{Reader: f, total: info.Size(), report: func(done, total int64) {
				store.WorkProgress(ctx, "restore_read", int(done), int(total))
			}}
		}
		e = store.ImportLogicalOnce(store.WithBackupRestore(ctx), db, input, digest)
	}
	f.Close()
	if e != nil {
		if errors.Is(e, store.ErrNotEmpty) {
			return false, fmt.Errorf("restored %s cannot be imported: %w; point the server at an empty database or remove the file", LogicalDumpFile, e)
		}
		return false, fmt.Errorf("import %s: %w", LogicalDumpFile, e)
	}
	if e = os.Rename(path, path+".imported"); e != nil {
		return true, e
	}
	syncDir(dataDir)
	return true, nil
}
