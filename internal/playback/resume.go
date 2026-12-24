package playback

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("playback", 1, `
CREATE TABLE playback_resume (
	user_id      INTEGER NOT NULL,
	rating_key   INTEGER NOT NULL,
	release_id   TEXT    NOT NULL,
	release_json TEXT    NOT NULL,
	nzb_hash     TEXT    NOT NULL,
	profile      TEXT    NOT NULL DEFAULT '',
	size         INTEGER NOT NULL DEFAULT 0,
	duration_ms  INTEGER NOT NULL DEFAULT 0,
	updated_at   INTEGER NOT NULL,
	PRIMARY KEY (user_id, rating_key)
);
CREATE INDEX playback_resume_release ON playback_resume(release_id);
CREATE INDEX playback_resume_hash ON playback_resume(nzb_hash);
`)
	// Catalogue language is per-title context, not part of the profile
	// selection key. Rows remember the language a release was chosen
	// under so a later edit can drop that memory without changing the
	// stored `Name|<16 hex>` profile column.
	// Released main owns playback/3. Payload incarnations are playback/4.
	store.Register("playback", 3, `ALTER TABLE playback_resume ADD COLUMN original_language TEXT NOT NULL DEFAULT '';`)
	store.RegisterAfter("playback_resume_selector", "playback")
	store.Register("playback_resume_selector", 1, `ALTER TABLE playback_resume ADD COLUMN version_selector TEXT NOT NULL DEFAULT '';`)
	store.RegisterAfter("playback_resume_health", "playback")
	store.Register("playback_resume_health", 1, `ALTER TABLE playback_resume ADD COLUMN health_verified INTEGER NOT NULL DEFAULT 0;`)
	store.RegisterAfter("playback_resume_selection", "playback")
	store.Register("playback_resume_selection", 1, `ALTER TABLE playback_resume ADD COLUMN selection_version BIGINT NOT NULL DEFAULT 0;`)
	// Keep the existing playback migration immutable; indexes have their own
	// component history.
	store.Register("playback_index", 1, `CREATE TABLE playback_index (
	user_id INTEGER NOT NULL, rating_key INTEGER NOT NULL, release_id TEXT NOT NULL,
	points_json TEXT NOT NULL, PRIMARY KEY (user_id, rating_key, release_id)
);`)
	store.Register("playback_index", 2, `ALTER TABLE playback_index ADD COLUMN source TEXT NOT NULL DEFAULT '';`)
	store.Register("playback_index", 3, `ALTER TABLE playback_index ADD COLUMN file_binding TEXT NOT NULL DEFAULT '';`)
}

// maxResumeKeyframes caps persisted keyframe indexes while still fitting full
// feature-length UHD Blu-ray remuxes (1s GOP -> ~9k-15k stss entries) without
// truncating them and losing exact mp4_stss provenance.
const maxResumeKeyframes = 32768

// ResumePoint is the release that last served a user's title, so a resume
// (or a prefetched next episode) opens the same release and hits cached
// segments without asking the indexer again.
type ResumePoint struct {
	UserID          int64
	Key             core.RatingKey
	Release         core.Release
	VersionSelector string // non-Auto configured slot selector this play fulfilled, "" for Auto
	NZB             []byte
	Profile         string        // quality profile name it was resolved for
	Size            int64         // media file size, 0 if never opened
	Duration        time.Duration // probed duration, 0 if unknown
	HealthVerified  bool          // release passed full/pre-validated health verification
	Keyframes       []core.KeyframePoint
	UpdatedAt       time.Time

	// profileKey is the stored `Name|<key>` value (a plain name on
	// legacy records); Profile above exposes the name only.
	profileKey string
	// originalLanguage is the catalogue language the release was chosen
	// under. Empty on rows written before that context was stored.
	originalLanguage string
	// nzbHash is the stored payload's hash; set on stored points, which a
	// track view may return without NZB.
	nzbHash string
}

// payloadHash is the hash of the point's payload.
func (p *ResumePoint) payloadHash() string {
	if p.nzbHash != "" {
		return p.nzbHash
	}
	if len(p.NZB) > 0 {
		return nzbHash(p.NZB)
	}
	return ""
}

// ReleaseID is the stable release identifier.
func (p *ResumePoint) ReleaseID() string { return p.Release.ID }

// profileKey is the stored form of a profile's selection key:
// `Name|<key>`, where key is p.SelectionKey — the hash of the
// configured definition computed pre-clamp by SelectProfile, so caps
// are not an input and the same definition keys identically for
// every client. Profiles built outside SelectProfile (tests/stubs)
// have no SelectionKey: fall back to the same canonical hash of the
// object's own fields. Release rules are included in that hash.
func profileKey(p core.QualityProfile) string {
	return p.SelectionIdentity()
}

// profileName is the bare profile name of a stored profile value.
// New records are `Name|<16 lowercase hex>`. The suffix is stripped
// only when the last "|" introduces that key, so a legacy name or an
// owner name that itself contains "|" stays intact.
func profileName(stored string) string {
	i := strings.LastIndex(stored, "|")
	if i < 0 || !selectionKeySuffix(stored[i+1:]) {
		return stored
	}
	return stored[:i]
}

func selectionKeySuffix(s string) bool {
	if len(s) != 16 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return true
}

type resumeRecord struct {
	userID       int64
	key          core.RatingKey
	releaseID    string
	release      core.Release
	nzbHash      string
	previousHash string // set only when updating the target of a playing add-on
	// A queued renewal can absorb an earlier write while it is being
	// replayed. These hashes are predecessors from that same selection.
	mergedPredecessors []string
	profile            string
	originalLanguage   string
	versionSelector    string
	size               int64
	duration           time.Duration
	healthVerified     bool
	updatedAt          time.Time
	selectionVersion   int64
}

// order describes the selection currently associated with a payload.
type resumeOrder struct {
	version int64
	hash    string
	release string
}

func (rec resumeRecord) order(hash string) resumeOrder {
	version := rec.selectionVersion
	if version == 0 && !rec.updatedAt.IsZero() {
		version = rec.updatedAt.UnixNano()
	}
	return resumeOrder{version: version, hash: hash, release: rec.release.ID}
}

// supersedes is shared by the transaction, outage merge and live publication.
// A renewal keeps the selection version and must name its current payload.
// An exact repeat may fill in probe facts, but equal versions cannot switch
// sources. Legacy rows start at the beginning of their recorded millisecond.
func (rec resumeRecord) supersedes(hash string, current resumeOrder) bool {
	next := rec.order(hash)
	if next.version == current.version && next.release == current.release &&
		(next.hash == current.hash || slices.Contains(rec.mergedPredecessors, current.hash)) {
		return true
	}
	if rec.previousHash != "" {
		return next.version == current.version && current.hash == rec.previousHash && next.release == current.release
	}
	return current.hash == "" || next.version > current.version
}

// Allocate before dispatching async work. A process-wide sequence needs no
// per-key state and orders selections even with a frozen or regressing clock.
func (s *resumeStore) nextSelectionVersion(at time.Time) int64 {
	for {
		last := s.selectionSequence.Load()
		next := max(at.UnixNano(), last+1)
		if s.selectionSequence.CompareAndSwap(last, next) {
			return next
		}
	}
}

// resumeStore persists playback_resume rows; NZB bytes live on disk,
// content-addressed by SHA-256, so a resume never needs the indexer.
type resumeStore struct {
	db  *sql.DB
	dir string
	// mutations counts the writes this process starts on resume records and
	// their indexes, so the pin loop can tell an idle pass from a changed one.
	mutations atomic.Uint64
	// held keeps resume records (and their keyframe indexes) through a
	// database outage on a clustered node; nil writes synchronously.
	held *store.Outbox[resumeKey, resumeWrite]

	payload *payloadStore

	nzbMu    sync.Mutex
	nzbCache map[string][]byte
	// payloadChecked holds "hash|key" for stored payloads this process has
	// read, verified and matched to that title (guarded by nzbMu), so a
	// view that only shows the release's tracks need not read it again.
	payloadChecked map[string]bool

	// fresh is the resume row this process last confirmed. A repeated play
	// of the same release skips the database read that only checks sameness.
	// live is the same choice kept for the next prepare, so that prepare does
	// not read the database or the NZB file while the durable write is still
	// catching up.
	freshMu sync.Mutex
	fresh   map[resumeKey]resumeFresh
	live    map[resumeKey]resumeLive
	// otherProfiles holds the copies that a play under another quality
	// profile replaced in live, least recently replaced first.
	otherProfiles []otherProfileCopy
	// liveGen invalidates a save's late publish. Expiry can delete the row
	// after it commits and before the in-memory copy is stored; publishing
	// that copy would resurrect a resume the reconciler already dropped.
	liveGen           map[resumeKey]uint64
	liveSequence      uint64
	selectionSequence atomic.Int64
	// beforeLiveNote, when set, runs after the row commits and before the
	// in-memory copy is published. Tests use it to expire the row in that window.
	beforeLiveNote func()

	// orphanSeen holds the index and probe rows the last orphan sweep found
	// with no resume row (guarded by orphanMu); see sweepOrphans.
	orphanMu         sync.Mutex
	orphanSeen       map[orphanRow]bool
	orphanScheduleMu sync.Mutex
	orphanNext       time.Time
}

type resumeLive struct {
	order            resumeOrder
	gen              uint64
	profile          string
	originalLanguage string
	versionSelector  string
	releaseID        string
	size             int64
	duration         time.Duration
	res              *core.Resolution
	probe            *probeCache
	probeSelection   viewerProbeSelection
}

// otherProfileCopy is the last copy a viewer's title used under a profile
// that is no longer its newest one.
type otherProfileCopy struct {
	key resumeKey
	resumeLive
}

// These bound the copies kept for other profiles, across all viewers.
const (
	maxOtherProfileCopies = 64
	maxOtherProfileBytes  = 32 << 20
)

type resumeFresh struct {
	order            resumeOrder
	hash             string
	release          string
	profile          string
	originalLanguage string
	versionSelector  string
	size             int64
	duration         time.Duration
	healthVerified   bool
	scope            core.SelectedFileScope
	content          resumeContent
}

type resumeKey struct {
	user int64
	key  core.RatingKey
}

// resumeWrite is one resume record whose NZB is already on disk.
type resumeWrite struct {
	rec    resumeRecord
	lease  *nzbLease
	points []core.KeyframePoint
	// probe travels in the same write as the record, so the persisted
	// probe can never land before (or outlive a queued replacement of)
	// the resume row it describes.
	probe    core.MediaInfo
	nzb      []byte
	keepLive bool // a coalesced write still owns the same live selection
}

// maxHeldResumes bounds resume records held through an outage (each may
// carry a keyframe index).
const maxHeldResumes = 1000

// hold makes record writes survive a database outage.
func (s *resumeStore) hold(avail *store.Availability, log *slog.Logger) {
	s.held = store.NewOutbox(store.OutboxOptions[resumeKey, resumeWrite]{
		SQLiteDB: s.db,
		Name:     "playback resume", Availability: avail, Logger: log, Cap: maxHeldResumes,
		Timeout:      3 * time.Second,
		MergeByValue: true,
		MergeWithDiscard: func(old, new resumeWrite) (resumeWrite, resumeWrite) {
			if old.rec.order(old.lease.hash).version > new.rec.order(new.lease.hash).version {
				old, new = new, old
			}
			if !new.rec.supersedes(new.lease.hash, old.rec.order(old.lease.hash)) {
				return old, new
			}
			if new.rec.previousHash != "" && new.rec.previousHash == old.lease.hash {
				new.rec.mergedPredecessors = append(slices.Clone(old.rec.mergedPredecessors), old.lease.hash)
				new.rec.previousHash = old.rec.previousHash
			}
			old.keepLive = old.rec.order(old.lease.hash) == new.rec.order(new.lease.hash)
			return new, old
		},
		Discard: func(w resumeWrite, err error) {
			if !w.keepLive {
				s.discardLive(w.rec, w.lease.hash)
			}
			if w.lease.commitUnknown.Load() {
				return
			}
			if err == nil {
				s.payload.queueRelease(w.lease.owner)
			} else {
				s.releaseNZB(w.lease)
			}
		},
		Apply: func(ctx context.Context, _ resumeKey, w resumeWrite) error {
			applied, err := s.writeBundle(ctx, w.rec, w.lease, w.points, w.probe, w.nzb)
			if err != nil {
				return err
			}
			if !applied {
				s.discardLive(w.rec, w.lease.hash)
			}
			if applied || !w.lease.commitUnknown.Load() {
				s.releaseNZB(w.lease)
			}
			return nil
		},
	})
}

// close writes held records (bounded by ctx).
func (s *resumeStore) close(ctx context.Context) error {
	var err error
	if s.held != nil {
		err = s.held.Close(ctx)
	}
	s.payload.drainBackground(ctx)
	s.payload.close()
	return errors.Join(err, s.payload.pendingError())
}

// putWithProbe is put plus the probed facts of the serving generation,
// persisted in the same (possibly held) write as the resume row.
func (s *resumeStore) putWithProbe(ctx context.Context, rec resumeRecord, nzb []byte, points []core.KeyframePoint, probe core.MediaInfo) error {
	forgetResume(ctx, rec.userID, rec.key)
	if len(nzb) == 0 {
		return errors.New("playback: empty nzb")
	}
	hash := nzbHash(nzb)
	content := resumeContentOf(probe, points)
	if rec.previousHash == "" {
		if observed, ok := s.resumeCurrent(ctx, rec, hash, content, probe); ok {
			if applied, err := s.advanceCurrentSelection(ctx, rec, hash, observed); err == nil && applied {
				s.rememberFresh(rec, hash, content)
				return nil
			}
		}
	}
	lease, err := s.acquireNZB(ctx, rec, nzb)
	if err != nil {
		return fmt.Errorf("playback: store nzb: %w", err)
	}
	if s.held != nil {
		queued, err := s.held.Write(ctx, resumeKey{rec.userID, rec.key}, resumeWrite{rec: rec, lease: lease, points: points, probe: probe, nzb: nzb})
		if !queued && err != nil && !lease.commitUnknown.Load() {
			s.releaseNZB(lease)
		}
		return err
	}
	applied, err := s.writeBundle(ctx, rec, lease, points, probe, nzb)
	if !errors.Is(err, errResumeCommitUnknown) {
		s.releaseNZB(lease)
	}
	if err == nil {
		if !applied {
			s.discardLive(rec, hash)
		} else if rec.previousHash == "" {
			s.rememberFresh(rec, hash, content)
		}
	}
	return err
}

func newResumeStore(db *sql.DB, dataDir string) (*resumeStore, error) {
	dir := filepath.Join(dataDir, "playback", "nzb")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("playback: nzb dir: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	payload, err := openPayloadStore(ctx, db, dir)
	if err != nil {
		return nil, err
	}
	s := &resumeStore{db: db, dir: dir, payload: payload}
	return s, nil
}

// sweepMinAge keeps the startup sweep away from files a concurrent save may
// still be writing or about to reference.
const sweepMinAge = time.Hour

// sweep removes temp files left by a crash mid-write and NZB files no
// resume record references (e.g. the process died between writing the
// file and inserting its row). It runs after listening.
func (s *resumeStore) sweep(ctx context.Context) {
	f, err := os.Open(s.dir)
	if err != nil {
		return
	}
	defer f.Close()
	cutoff := time.Now().Add(-sweepMinAge)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		entries, err := f.ReadDir(32)
		if len(entries) == 0 && err != nil {
			return
		}
		for _, e := range entries {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			name := e.Name()
			if e.IsDir() {
				continue
			}
			info, err := e.Info()
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
			switch {
			case strings.HasPrefix(name, "nzb-") && strings.HasSuffix(name, ".tmp"):
				var owners int
				if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM playback_payload_owners WHERE domain=?`, s.payload.domain).Scan(&owners); err == nil && owners == 0 {
					_ = os.Remove(filepath.Join(s.dir, name))
				}
			case strings.HasSuffix(name, ".nzb"):
				hash := strings.TrimSuffix(name, ".nzb")
				s.gcNZB(ctx, hash)
			}
		}
	}
}

func nzbHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s *resumeStore) nzbPath(hash string) string { return filepath.Join(s.dir, hash+".nzb") }

// acquireNZB commits a durable writer owner before touching the payload.
func (s *resumeStore) acquireNZB(ctx context.Context, rec resumeRecord, nzb []byte) (*nzbLease, error) {
	hash := nzbHash(nzb)
	owner, err := s.payload.reserve(ctx, rec.userID, "resume", "", fmt.Sprintf("%d/%d", rec.userID, rec.key), hash, "resume-write")
	if err != nil {
		return nil, err
	}
	if _, err := s.writeNZB(nzb); err != nil {
		s.payload.queueRelease(owner)
		return nil, err
	}
	return &nzbLease{hash: hash, owner: owner}, nil
}
func (s *resumeStore) releaseNZB(lease *nzbLease) error {
	err := s.payload.release(context.Background(), lease.owner)
	if err != nil {
		s.payload.queueRelease(lease.owner)
	}
	return err
}

func (s *resumeStore) writeNZB(nzb []byte) (string, error) {
	hash := nzbHash(nzb)
	p := s.nzbPath(hash)
	if _, err := os.Stat(p); err == nil {
		return hash, nil
	}
	if err := atomicfile.Write(p, nzb, 0600); err != nil {
		return "", err
	}
	return hash, nil
}

func (s *resumeStore) readNZB(hash string) ([]byte, error) {
	b, err := os.ReadFile(s.nzbPath(hash))
	if err != nil {
		return nil, err
	}
	if nzbHash(b) != hash {
		return nil, fmt.Errorf("playback: nzb %s is corrupt", hash)
	}
	return b, nil
}

type resumeContent struct {
	probe       string
	index       string
	indexSource core.KeyframeIndexSource
}

func resumeContentOf(probe core.MediaInfo, points []core.KeyframePoint) resumeContent {
	var content resumeContent
	if facts, ok := persistedProbeFacts(probe); ok {
		content.probe = probeFactsDigest(facts)
	}
	if len(points) > 0 {
		content.indexSource = persistedIndexSource(points, probe.KeyframesSource)
		raw, _ := json.Marshal(points[:min(len(points), maxResumeKeyframes)])
		content.index = nzbHash(raw)
	}
	return content
}

func (stored resumeContent) covers(incoming resumeContent) bool {
	return (incoming.probe == "" || stored.probe == incoming.probe) &&
		(incoming.index == "" || (stored.index == incoming.index && stored.indexSource == incoming.indexSource))
}

// resumeCurrent reports whether both the selection and the incoming durable
// facts are already stored.
func (s *resumeStore) resumeCurrent(ctx context.Context, rec resumeRecord, hash string, content resumeContent, probe core.MediaInfo) (resumeOrder, bool) {
	if order, ok := s.freshHit(rec, hash, content); ok {
		return order, true
	}
	got, err := s.get(ctx, rec.userID, rec.key)
	if err != nil || got == nil || got.release.ID == "" {
		return resumeOrder{}, false
	}
	if got.release.ID != rec.release.ID || !boundProbeSelection(rec.release.SelectedFileScope(), rec.size, hash, "").matches(
		boundProbeSelection(got.release.SelectedFileScope(), got.size, got.nzbHash, "")) || got.profile != rec.profile || got.originalLanguage != rec.originalLanguage || got.versionSelector != rec.versionSelector || got.size != rec.size || got.duration != rec.duration || got.healthVerified != rec.healthVerified {
		return resumeOrder{}, false
	}
	if content.probe != "" {
		var raw string
		var record probeFactsRecord
		if err := s.db.QueryRowContext(ctx, `SELECT info_json FROM playback_probe WHERE user_id=? AND rating_key=? AND release_id=? AND nzb_hash=? AND file_scope=?`,
			rec.userID, int64(rec.key), rec.release.ID, hash, encodeFileScope(rec.release.SelectedFileScope())).Scan(&raw); err != nil || !record.decode(raw) || record.Selection == nil {
			return resumeOrder{}, false
		}
		stored, ok := persistedProbeFacts(record.Info)
		if !ok {
			return resumeOrder{}, false
		}
		incoming, _ := persistedProbeFacts(probe)
		mergeKnownTrailerFacts(&incoming, stored)
		if probeFactsDigest(stored) != probeFactsDigest(incoming) {
			return resumeOrder{}, false
		}
	}
	if content.index != "" {
		var raw, source string
		if err := s.db.QueryRowContext(ctx, `SELECT points_json, source FROM playback_index WHERE user_id=? AND rating_key=? AND release_id=? AND file_binding=?`, rec.userID, int64(rec.key), rec.release.ID, indexBinding(hash, rec.release.SelectedFileScope())).Scan(&raw, &source); err != nil ||
			nzbHash([]byte(raw)) != content.index || validKeyframeIndexSource(core.KeyframeIndexSource(source)) != content.indexSource {
			return resumeOrder{}, false
		}
	}
	return got.order(hash), true
}

func (s *resumeStore) freshHit(rec resumeRecord, hash string, content resumeContent) (resumeOrder, bool) {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	got, ok := s.fresh[resumeKey{rec.userID, rec.key}]
	if !ok || got.release != rec.release.ID || !boundProbeSelection(rec.release.SelectedFileScope(), rec.size, hash, "").matches(
		boundProbeSelection(got.scope, got.size, got.hash, "")) || got.profile != rec.profile || got.originalLanguage != rec.originalLanguage || got.versionSelector != rec.versionSelector || got.size != rec.size || got.duration != rec.duration || got.healthVerified != rec.healthVerified {
		return resumeOrder{}, false
	}
	return got.order, got.content.covers(content)
}

func (s *resumeStore) rememberFresh(rec resumeRecord, hash string, content resumeContent) {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	if s.fresh == nil {
		s.fresh = map[resumeKey]resumeFresh{}
	}
	k := resumeKey{rec.userID, rec.key}
	order := rec.order(hash)
	if s.fresh[k].order.version > order.version {
		return
	}
	s.fresh[k] = resumeFresh{
		order: order,
		hash:  hash, release: rec.release.ID, profile: rec.profile, originalLanguage: rec.originalLanguage,
		versionSelector: rec.versionSelector, size: rec.size, duration: rec.duration, healthVerified: rec.healthVerified,
		scope: rec.release.SelectedFileScope(), content: content,
	}
}

func (s *resumeStore) bumpLiveGenLocked(k resumeKey) uint64 {
	if s.liveGen == nil {
		s.liveGen = map[resumeKey]uint64{}
	}
	s.liveSequence++
	s.liveGen[k] = s.liveSequence
	return s.liveSequence
}

func (s *resumeStore) storeLiveLocked(rec resumeRecord, nzb []byte, probe ...*probeCache) {
	res := &core.Resolution{
		Title:           rec.key,
		ProfileIdentity: rec.profile,
		Release:         rec.release,
		NZB:             append([]byte(nil), nzb...),
		HealthVerified:  rec.healthVerified,
		ResolvedAt:      rec.updatedAt,
		VersionSelector: rec.versionSelector,
	}
	if s.live == nil {
		s.live = map[resumeKey]resumeLive{}
	}
	k := resumeKey{rec.userID, rec.key}
	var pc *probeCache
	var selection viewerProbeSelection
	prev, hasPrev := s.live[k]
	s.keepOtherProfileLocked(k, prev, rec.profile)
	hash := nzbHash(nzb)
	binding := boundProbeSelection(rec.release.SelectedFileScope(), rec.size, hash, torrentProbeIdentity(nzb))
	sameFile := hasPrev && prev.releaseID == rec.release.ID && binding.matches(
		boundProbeSelection(prev.res.Release.SelectedFileScope(), prev.size, prev.order.hash, torrentProbeIdentity(prev.res.NZB)))
	if len(probe) > 0 && probe[0] != nil {
		pc = probe[0]
		selection = openedViewerProbe(rec.release, nzb, pc.info.Size)
		if len(pc.points) == 0 && sameFile && prev.probe != nil && len(prev.probe.points) > 0 {
			cp := cloneProbeCache(pc)
			cp.points = append([]IndexPoint(nil), prev.probe.points...)
			cp.pointsSource = prev.probe.pointsSource
			pc = cp
		}
	} else if sameFile && prev.probe != nil {
		pc = cloneProbeCache(prev.probe)
		pc.nzbHash = nzbHash(nzb)
		selection = openedViewerProbe(rec.release, nzb, pc.info.Size)
	}
	s.live[k] = resumeLive{
		gen:     s.liveGen[k],
		order:   rec.order(hash),
		profile: rec.profile, originalLanguage: rec.originalLanguage, versionSelector: rec.versionSelector, releaseID: rec.release.ID,
		size: rec.size, duration: rec.duration, res: res, probe: pc, probeSelection: selection,
	}
}

// keepOtherProfileLocked keeps prev for its own profile when next is another
// one. The copy being stored replaces whatever was kept for next.
func (s *resumeStore) keepOtherProfileLocked(k resumeKey, prev resumeLive, next string) {
	s.otherProfiles = slices.DeleteFunc(s.otherProfiles, func(c otherProfileCopy) bool {
		return c.key == k && (c.profile == next || c.profile == prev.profile)
	})
	if prev.res == nil || prev.profile == next || len(prev.res.NZB) > maxOtherProfileBytes {
		return
	}
	if prev.probe != nil {
		// The stream facts are needed for the codec check. The keyframe
		// index is large and is read again when the copy opens.
		facts := *prev.probe
		facts.points, facts.pointsSource = nil, ""
		prev.probe = &facts
	}
	s.otherProfiles = append(s.otherProfiles, otherProfileCopy{k, prev})
	size := 0
	for _, c := range s.otherProfiles {
		size += len(c.res.NZB)
	}
	for len(s.otherProfiles) > maxOtherProfileCopies || size > maxOtherProfileBytes {
		size -= len(s.otherProfiles[0].res.NZB)
		s.otherProfiles = slices.Delete(s.otherProfiles, 0, 1)
	}
}

// forgetOtherProfiles drops the matching copies kept for other profiles.
func (s *resumeStore) forgetOtherProfiles(match func(otherProfileCopy) bool) {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	s.otherProfiles = slices.DeleteFunc(s.otherProfiles, match)
}

// noteLive publishes a resume for the next prepare immediately. It supersedes
// any save that has not published yet.
func (s *resumeStore) noteLive(rec resumeRecord, nzb []byte, probe ...*probeCache) uint64 {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	k := resumeKey{rec.userID, rec.key}
	if !rec.supersedes(nzbHash(nzb), s.live[k].order) {
		return 0
	}
	gen := s.bumpLiveGenLocked(k)
	s.storeLiveLocked(rec, nzb, probe...)
	return gen
}

func (s *resumeStore) refreshLiveTarget(gen uint64, rec resumeRecord, nzb []byte) bool {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	k := resumeKey{rec.userID, rec.key}
	if gen == 0 || s.liveGen[k] != gen || !rec.supersedes(nzbHash(nzb), s.live[k].order) {
		return false
	}
	s.storeLiveLocked(rec, nzb)
	return true
}

// Drop only the optimistic copy of the rejected write. A later selection
// (or a later URL renewal of the same selection) may already be serving.
func (s *resumeStore) discardLive(rec resumeRecord, hash string) {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	k := resumeKey{rec.userID, rec.key}
	if live, ok := s.live[k]; ok && live.order == rec.order(hash) {
		delete(s.live, k)
		delete(s.fresh, k)
		if s.liveGen[k] == live.gen {
			delete(s.liveGen, k)
		}
	}
}

func (s *resumeStore) noteLiveIndex(userID int64, key core.RatingKey, rel core.Release, nzb []byte, size int64, points []IndexPoint, source core.KeyframeIndexSource) {
	if s == nil || len(points) == 0 || rel.ID == "" {
		return
	}
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	k := resumeKey{userID, key}
	got, ok := s.live[k]
	if !ok || got.probe == nil || got.releaseID != rel.ID || !boundProbeSelection(rel.SelectedFileScope(), size, nzbHash(nzb), torrentProbeIdentity(nzb)).matches(
		boundProbeSelection(got.res.Release.SelectedFileScope(), got.size, got.order.hash, torrentProbeIdentity(got.res.NZB))) {
		return
	}
	cp := cloneProbeCache(got.probe)
	cp.points = append([]IndexPoint(nil), points...)
	cp.pointsSource = validKeyframeIndexSource(source)
	got.probe = cp
	s.live[k] = got
}

// liveProbeHash is liveProbe for the payload with this hash ("" matches any).
func (s *resumeStore) liveProbeHash(userID int64, key core.RatingKey, releaseID, hash string, binding ...viewerProbeSelection) *probeCache {
	if s == nil || releaseID == "" {
		return nil
	}
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	got, ok := s.live[resumeKey{userID, key}]
	if !ok || got.probe == nil || got.releaseID != releaseID {
		return nil
	}
	if hash != "" && got.probe.nzbHash != "" && got.probe.nzbHash != hash {
		return nil
	}
	if len(binding) > 0 && !binding[0].matches(boundProbeSelection(got.res.Release.SelectedFileScope(), got.size, got.order.hash, "")) {
		return nil
	}
	copyInfo := core.CloneMediaInfo(got.probe.info)
	return &probeCache{
		releaseID:    got.probe.releaseID,
		info:         copyInfo,
		points:       append([]IndexPoint(nil), got.probe.points...),
		pointsSource: got.probe.pointsSource,
		needsAugment: got.probe.needsAugment,
		nzbHash:      got.probe.nzbHash,
		fileScope:    encodeFileScope(got.res.Release.SelectedFileScope()),
	}
}

// claimLive reserves the next publish. A forget between the claim and
// publishLive drops the publish, so expiry cannot be undone by the save
// that just lost the row.
func (s *resumeStore) claimLive(user int64, key core.RatingKey) uint64 {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	return s.bumpLiveGenLocked(resumeKey{user, key})
}

// releaseLiveClaim removes an unpublished claim or restores the token of
// the live target it had provisionally superseded.
func (s *resumeStore) releaseLiveClaim(gen uint64, k resumeKey) {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	if s.liveGen[k] != gen {
		return
	}
	if live, ok := s.live[k]; ok {
		s.liveGen[k] = live.gen
	} else {
		delete(s.liveGen, k)
	}
}

func (s *resumeStore) publishLive(gen uint64, rec resumeRecord, nzb []byte) {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	k := resumeKey{rec.userID, rec.key}
	if gen == 0 || s.liveGen[k] != gen || !rec.supersedes(nzbHash(nzb), s.live[k].order) {
		return
	}
	s.storeLiveLocked(rec, nzb)
}

func (s *resumeStore) rememberedResolution(userID int64, key core.RatingKey, profile core.QualityProfile, profileKey, original string, caps core.ClientCaps) *core.Resolution {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	return s.live[resumeKey{userID, key}].resolution(profile, profileKey, original, caps)
}

// otherProfileResolution is rememberedResolution for a copy that a play
// under another profile has replaced.
func (s *resumeStore) otherProfileResolution(userID int64, key core.RatingKey, profile core.QualityProfile, profileKey, original string, caps core.ClientCaps) *core.Resolution {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	for _, c := range s.otherProfiles {
		if c.key == (resumeKey{userID, key}) && c.profile == profileKey {
			return c.resolution(profile, profileKey, original, caps)
		}
	}
	return nil
}

// resolution returns the copy when it still fits this profile and client.
func (got resumeLive) resolution(profile core.QualityProfile, profileKey, original string, caps core.ClientCaps) *core.Resolution {
	if got.res == nil || got.profile != profileKey || got.releaseID == "" {
		return nil
	}
	if caps.BroadcastBitrateKbps > 0 && (got.size <= 0 || got.duration <= 0) {
		return nil
	}
	if caps.BroadcastBitrateKbps > 0 {
		file := got.res.Release
		file.Size = got.size
		if got.probe != nil {
			if video := got.probe.info.Video(); video != nil {
				file.Info.Height = max(file.Info.Height, core.ResolutionTier(video.Width, video.Height))
			}
		}
		if !releasepolicy.ChannelSourceAllowed(file, got.duration, caps) || (caps.PreloadsChannelSource() && got.probe != nil && !releasepolicy.ChannelPreloadMediaAllowed(file, "", got.probe.info, caps)) {
			return nil
		}
	}
	if !rememberedOriginalAudioCurrent(profile, got.originalLanguage, original, got.res.Release) || !offlineSourceFits(got.res.Release, caps, got.size, got.duration) || !sourceFitsBitrate(got.size, got.duration, 0, caps.ChannelSourceBitrateLimit()) {
		return nil
	}
	if got.probe != nil && !rememberedInfoCodecCurrent(got.probe.info, caps) {
		return nil
	}
	cp := *got.res
	cp.NZB = append([]byte(nil), got.res.NZB...)
	return &cp
}

func (s *resumeStore) livePoint(userID int64, key core.RatingKey) *ResumePoint {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	got, ok := s.live[resumeKey{userID, key}]
	if !ok || got.res == nil {
		return nil
	}
	return &ResumePoint{
		UserID: userID, Key: key, Release: got.res.Release, VersionSelector: got.versionSelector, NZB: append([]byte(nil), got.res.NZB...),
		Profile: profileName(got.profile), Size: got.size, Duration: got.duration, HealthVerified: got.res.HealthVerified, UpdatedAt: got.res.ResolvedAt,
		profileKey: got.profile, originalLanguage: got.originalLanguage,
	}
}

func (s *resumeStore) forgetFresh(user int64, key core.RatingKey) {
	s.freshMu.Lock()
	s.forgetFreshLocked(resumeKey{user, key})
	s.freshMu.Unlock()
}

func (s *resumeStore) forgetFreshLocked(k resumeKey) {
	delete(s.liveGen, k)
	delete(s.fresh, k)
	delete(s.live, k)
	s.otherProfiles = slices.DeleteFunc(s.otherProfiles, func(c otherProfileCopy) bool { return c.key == k })
}

// invalidateLocalTitle evicts cached source choices. A zero key evicts all titles.
func (s *resumeStore) invalidateLocalTitle(ctx context.Context, key core.RatingKey) {
	reqmemo.ForgetPrefix(ctx, "playback:resume:")
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	for id := range s.fresh {
		if titleIncludes(key, id.key) {
			s.forgetFreshLocked(id)
		}
	}
	for id := range s.live {
		if titleIncludes(key, id.key) {
			s.forgetFreshLocked(id)
		}
	}
	s.otherProfiles = slices.DeleteFunc(s.otherProfiles, func(c otherProfileCopy) bool { return titleIncludes(key, c.key.key) })
	// Claim-only keys carry a publication token without a live entry.
	for id := range s.liveGen {
		if titleIncludes(key, id.key) {
			s.forgetFreshLocked(id)
		}
	}
}

func (s *resumeStore) cachedNZB(hash string) ([]byte, bool) {
	s.nzbMu.Lock()
	defer s.nzbMu.Unlock()
	b, ok := s.nzbCache[hash]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), b...), true
}

// payloadCheckedMax bounds the remembered payload checks.
const payloadCheckedMax = 4096

func payloadCheckKey(hash string, key core.RatingKey) string {
	return hash + "|" + strconv.FormatInt(int64(key), 10)
}

// notePayloadChecked records that the payload with hash was read intact and
// matches key.
func (s *resumeStore) notePayloadChecked(hash string, key core.RatingKey) {
	s.nzbMu.Lock()
	defer s.nzbMu.Unlock()
	if s.payloadChecked == nil || len(s.payloadChecked) >= payloadCheckedMax {
		s.payloadChecked = map[string]bool{}
	}
	s.payloadChecked[payloadCheckKey(hash, key)] = true
}

// payloadStillChecked reports that the payload with hash was verified for
// key and its file is still there. Payload files are named by their hash.
func (s *resumeStore) payloadStillChecked(hash string, key core.RatingKey) bool {
	s.nzbMu.Lock()
	ok := s.payloadChecked[payloadCheckKey(hash, key)]
	s.nzbMu.Unlock()
	if !ok {
		return false
	}
	if _, err := os.Stat(s.nzbPath(hash)); err != nil {
		return false
	}
	return true
}

func (s *resumeStore) rememberNZB(hash string, b []byte) {
	if hash == "" || len(b) == 0 || len(b) > 1<<20 {
		return
	}
	s.nzbMu.Lock()
	defer s.nzbMu.Unlock()
	if s.nzbCache == nil {
		s.nzbCache = map[string][]byte{}
	}
	if len(s.nzbCache) >= 32 {
		for key := range s.nzbCache {
			delete(s.nzbCache, key)
			break
		}
	}
	s.nzbCache[hash] = append([]byte(nil), b...)
}

// readResumeNZB retains the actual payload across the filesystem read. A
// concurrent retention/invalidation delete cannot reclaim an admitted read.
func (s *resumeStore) readResumeNZB(ctx context.Context, rec *resumeRecord) ([]byte, error) {
	if b, ok := s.cachedNZB(rec.nzbHash); ok {
		return b, nil
	}
	// A payload that is gone cannot be read; do not take an ownership
	// transaction (three writes and their release) to find that out on
	// every view of the title.
	if !validPayloadID(rec.nzbHash) {
		return nil, core.ErrNotAvailable
	}
	if _, err := os.Stat(s.nzbPath(rec.nzbHash)); err != nil {
		return nil, err
	}
	owner, err := s.payload.reserve(ctx, rec.userID, "resume", "", fmt.Sprintf("%d/%d", rec.userID, rec.key), rec.nzbHash, "resume-read")
	if err != nil {
		return nil, err
	}
	b, readErr := s.readNZB(rec.nzbHash)
	if err := s.payload.releaseOwned(context.Background(), owner, false, nil, true); err != nil {
		s.payload.queueRelease(owner)
	}
	if readErr == nil {
		s.rememberNZB(rec.nzbHash, b)
	}
	return b, readErr
}

func (s *resumeStore) save(ctx context.Context, rec resumeRecord, nzb []byte) error {
	s.mutations.Add(1)
	forgetResume(ctx, rec.userID, rec.key)
	if len(nzb) == 0 {
		return errors.New("playback: empty nzb")
	}
	// Claim before the row is visible. Expiry that wins after the commit
	// removes the claim and the publish below does not restore the copy.
	rec.selectionVersion = s.nextSelectionVersion(rec.updatedAt)
	gen := s.claimLive(rec.userID, rec.key)
	defer s.releaseLiveClaim(gen, resumeKey{rec.userID, rec.key})
	lease, err := s.acquireNZB(ctx, rec, nzb)
	if err != nil {
		return err
	}
	applied, err := s.writeBundle(ctx, rec, lease, nil, core.MediaInfo{}, nzb)
	if !errors.Is(err, errResumeCommitUnknown) {
		s.releaseNZB(lease)
	}
	if applied {
		if s.beforeLiveNote != nil {
			s.beforeLiveNote()
		}
		// The in-process copy is what ResumeFor reads first. A later
		// Remember has to replace the copy left by the play that just ended.
		s.publishLive(gen, rec, nzb)
	}
	return err
}

func saveResumeRowTx(ctx context.Context, tx *sql.Tx, rec resumeRecord, hash string) error {
	rel, err := json.Marshal(rec.release)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM playback_index WHERE user_id=? AND rating_key=? AND release_id<>?`, rec.userID, int64(rec.key), rec.release.ID); err != nil {
		return err
	}
	hv := 0
	if rec.healthVerified {
		hv = 1
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO playback_resume (user_id, rating_key, release_id, release_json, nzb_hash, profile, original_language, version_selector, size, duration_ms, health_verified, updated_at, selection_version)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, rating_key) DO UPDATE SET
	release_id=excluded.release_id, release_json=excluded.release_json, nzb_hash=excluded.nzb_hash,
	profile=excluded.profile, original_language=excluded.original_language, version_selector=excluded.version_selector,
	size=excluded.size, duration_ms=excluded.duration_ms, health_verified=excluded.health_verified, updated_at=excluded.updated_at, selection_version=excluded.selection_version`,
		rec.userID, int64(rec.key), rec.release.ID, string(rel), hash, rec.profile, rec.originalLanguage, rec.versionSelector, rec.size,
		rec.duration.Milliseconds(), hv, rec.updatedAt.UnixMilli(), rec.order(hash).version)
	return err
}

const resumeColumns = `user_id, rating_key, release_id, release_json, nzb_hash, profile, original_language, version_selector, size, duration_ms, health_verified, updated_at, selection_version`

func scanResume(sc interface{ Scan(...any) error }) (resumeRecord, error) {
	var (
		rec          resumeRecord
		key          int64
		relJSON      string
		durMS, updMS int64
		hv           int
	)
	if err := sc.Scan(&rec.userID, &key, &rec.releaseID, &relJSON, &rec.nzbHash, &rec.profile, &rec.originalLanguage, &rec.versionSelector, &rec.size, &durMS, &hv, &updMS, &rec.selectionVersion); err != nil {
		return rec, err
	}
	rec.key = core.RatingKey(key)
	rec.duration = time.Duration(durMS) * time.Millisecond
	rec.healthVerified = hv != 0
	rec.updatedAt = time.UnixMilli(updMS)
	if err := json.Unmarshal([]byte(relJSON), &rec.release); err != nil {
		return rec, fmt.Errorf("playback: resume release json: %w", err)
	}
	if rec.release.ID == "" {
		rec.release.ID = rec.releaseID
	}
	return rec, nil
}

// get returns the record for a user and title, or nil when there is none.
func resumeMemoKey(userID int64, key core.RatingKey) string {
	return "playback:resume:" + strconv.FormatInt(userID, 10) + ":" + strconv.FormatInt(int64(key), 10)
}

// resumeKeysMemoKey names a read request's set of a viewer's resume keys;
// it shares resumeMemoKey's prefix, so ForgetPrefix drops it too.
func resumeKeysMemoKey(userID int64) string {
	return "playback:resume:" + strconv.FormatInt(userID, 10) + ":keys"
}

// resumeKeySetMax bounds the keys a read request loads at once; a viewer
// with more is asked per title.
const resumeKeySetMax = 4096

type resumeKeySet struct {
	has      map[core.RatingKey]bool
	complete bool
}

// manyLookups counts a read request's resume lookups for a viewer and
// reports when they are past resumeKeySetAfter.
func (s *resumeStore) manyLookups(ctx context.Context, userID int64) bool {
	n, _ := reqmemo.Do(ctx, "playback:resume-lookups:"+strconv.FormatInt(userID, 10), func() (*atomic.Int32, error) {
		return new(atomic.Int32), nil
	})
	return n.Add(1) > resumeKeySetAfter
}

// forgetResume drops a read request's memo of one record and of the set.
func forgetResume(ctx context.Context, userID int64, key core.RatingKey) {
	reqmemo.Forget(ctx, resumeMemoKey(userID, key))
	reqmemo.Forget(ctx, resumeMemoKey(userID, key)+":snapshot")
	reqmemo.Forget(ctx, resumeKeysMemoKey(userID))
	reqmemo.ForgetPrefix(ctx, resumeMemoKey(userID, key)+":probe:")
}

// resumeKeySetAfter is how many titles a read request looks up one by one
// before it reads the viewer's whole key set instead.
const resumeKeySetAfter = 8

// A list builds several stream views per item, each asking for its resume
// record, so a read request reads each record once. Past a few titles it
// reads which titles have a record at all, once: a Home or list page asks
// for every title it shows, and most have none.
func (s *resumeStore) get(ctx context.Context, userID int64, key core.RatingKey) (*resumeRecord, error) {
	memoKey := resumeMemoKey(userID, key)
	rec, err := reqmemo.Snapshot(ctx, memoKey, func() (*resumeRecord, error) {
		if preloaded, ok := reqmemo.Lookup[*resumeRecord](ctx, memoKey); ok {
			return preloaded, nil
		}
		if reqmemo.Active(ctx) && s.manyLookups(ctx, userID) {
			set, err := reqmemo.Do(ctx, resumeKeysMemoKey(userID), func() (resumeKeySet, error) {
				rows, err := s.db.QueryContext(ctx, `SELECT rating_key FROM playback_resume WHERE user_id=? LIMIT ?`, userID, resumeKeySetMax+1)
				if err != nil {
					return resumeKeySet{}, err
				}
				defer rows.Close()
				set := resumeKeySet{has: map[core.RatingKey]bool{}}
				for rows.Next() {
					var k int64
					if err := rows.Scan(&k); err != nil {
						return resumeKeySet{}, err
					}
					set.has[core.RatingKey(k)] = true
				}
				set.complete = len(set.has) <= resumeKeySetMax
				return set, rows.Err()
			})
			if err == nil && set.complete && !set.has[key] {
				return nil, nil
			}
		}
		row := s.db.QueryRowContext(ctx, `SELECT `+resumeColumns+` FROM playback_resume WHERE user_id=? AND rating_key=?`,
			userID, int64(key))
		rec, err := scanResume(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return &rec, nil
	})
	if err != nil || rec == nil {
		return nil, err
	}
	cp := *rec
	return &cp, nil
}

func (s *resumeStore) all(ctx context.Context) ([]resumeRecord, error) {
	return s.list(ctx, "")
}

func (s *resumeStore) list(ctx context.Context, releaseID string) ([]resumeRecord, error) {
	query := `SELECT ` + resumeColumns + ` FROM playback_resume`
	var args []any
	if releaseID != "" {
		query += ` WHERE release_id=?`
		args = append(args, releaseID)
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY updated_at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []resumeRecord
	for rows.Next() {
		rec, err := scanResume(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *resumeStore) delete(ctx context.Context, userID int64, key core.RatingKey) error {
	forgetResume(ctx, userID, key)
	var hash string
	err := s.db.QueryRowContext(ctx, `SELECT nzb_hash FROM playback_resume WHERE user_id=? AND rating_key=?`,
		userID, int64(key)).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		s.forgetFresh(userID, key)
		return nil
	}
	if err != nil {
		return err
	}
	// The record expired: nothing prunes its keyframe index any more (a
	// later save only replaces other releases' indexes for a live record).
	if err := s.deleteRows(ctx, userID, key, true); err != nil {
		return err
	}
	s.gcNZB(ctx, hash)
	return nil
}

// deleteRows deletes a viewer's resume row for a title and, with caches, the
// keyframe indexes and probes of every release of it.
func (s *resumeStore) deleteRows(ctx context.Context, userID int64, key core.RatingKey, caches bool) error {
	s.mutations.Add(1)
	// A concurrent sweep can see the SQL row disappear as soon as the
	// delete commits, so drop the live choice before the delete as well as
	// after it. Never hold freshMu across SQL: live readers sit on client
	// request paths.
	s.forgetFresh(userID, key)
	_, err := s.db.ExecContext(ctx, `DELETE FROM playback_resume WHERE user_id=? AND rating_key=?`, userID, int64(key))
	s.forgetFresh(userID, key)
	if err != nil {
		return err
	}
	if !caches {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM playback_index WHERE user_id=? AND rating_key=?`, userID, int64(key)); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM playback_probe WHERE user_id=? AND rating_key=?`, userID, int64(key))
	return err
}

// invalidateTitle drops a reusable source choice after an owner changes
// release policy. This table contains source identities, not watch progress.
// Each dropped choice takes its keyframe indexes and probes along, except
// for a viewer with a session of the title on this node (a reopen of the
// playing release reads them; the orphan sweep collects them after it ends),
// and payloads no row references any more are collected.
func (s *resumeStore) invalidateTitle(ctx context.Context, key core.RatingKey, sessions map[resumeKey]bool) error {
	s.mutations.Add(1)
	defer s.invalidateLocalTitle(ctx, key)
	var drop []resumeRecord
	single := key.Kind() != core.KindShow && key.Kind() != core.KindSeason
	if single {
		rows, err := s.db.QueryContext(ctx, `SELECT user_id, nzb_hash FROM playback_resume WHERE rating_key=?`, int64(key))
		if err != nil {
			return err
		}
		for rows.Next() {
			rec := resumeRecord{key: key}
			if err := rows.Scan(&rec.userID, &rec.nzbHash); err != nil {
				rows.Close()
				return err
			}
			drop = append(drop, rec)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	} else {
		records, err := s.all(ctx)
		if err != nil {
			return err
		}
		for _, rec := range records {
			if titleIncludes(key, rec.key) {
				drop = append(drop, rec)
			}
		}
	}
	hashes := map[string]bool{}
	for _, rec := range drop {
		if err := s.deleteRows(ctx, rec.userID, rec.key, !sessions[resumeKey{rec.userID, rec.key}]); err != nil {
			return err
		}
		if rec.nzbHash != "" {
			hashes[rec.nzbHash] = true
		}
	}
	for h := range hashes {
		s.gcNZB(ctx, h)
	}
	return nil
}

// gcNZB removes an NZB file no row references any more.
func (s *resumeStore) gcNZB(ctx context.Context, hash string) {
	if err := s.payload.gc(ctx, hash); err != nil {
		return
	}
}

func (rec *resumeRecord) point(nzb []byte) *ResumePoint {
	return &ResumePoint{
		nzbHash:         rec.nzbHash,
		UserID:          rec.userID,
		Key:             rec.key,
		Release:         rec.release,
		VersionSelector: rec.versionSelector,
		NZB:             nzb,
		Profile:         profileName(rec.profile),
		Size:            rec.size,
		Duration:        rec.duration,
		HealthVerified:  rec.healthVerified,
		UpdatedAt:       rec.updatedAt,

		profileKey:       rec.profile,
		originalLanguage: rec.originalLanguage,
	}
}

func validKeyframeIndexSource(source core.KeyframeIndexSource) core.KeyframeIndexSource {
	switch source {
	case core.KeyframeIndexMP4STSS, core.KeyframeIndexMP4SIDX, core.KeyframeIndexMKVCues:
		return source
	default:
		return ""
	}
}

func persistedIndexSource(points []core.KeyframePoint, source core.KeyframeIndexSource) core.KeyframeIndexSource {
	if len(points) == 0 || len(points) > maxResumeKeyframes {
		return ""
	}
	return validKeyframeIndexSource(source)
}

func (s *resumeStore) saveIndex(ctx context.Context, userID int64, key core.RatingKey, releaseID string, points []core.KeyframePoint, source core.KeyframeIndexSource) error {
	return s.writeIndex(ctx, userID, key, releaseID, points, source, nil)
}

// saveIndexForFile only attaches a late index if that file is still selected.
func (s *resumeStore) saveIndexForFile(ctx context.Context, userID int64, key core.RatingKey, rel core.Release, nzb []byte, size int64, points []core.KeyframePoint, source core.KeyframeIndexSource) error {
	want := boundProbeSelection(rel.SelectedFileScope(), size, nzbHash(nzb), torrentProbeIdentity(nzb))
	return s.writeIndex(ctx, userID, key, rel.ID, points, source, func(current resumeRecord) bool {
		return want.matches(s.storedProbeSelection(current.release.SelectedFileScope(), current.size, current.nzbHash, want))
	})
}

func (s *resumeStore) writeIndex(ctx context.Context, userID int64, key core.RatingKey, releaseID string, points []core.KeyframePoint, source core.KeyframeIndexSource, matches func(resumeRecord) bool) error {
	s.mutations.Add(1)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.lockResume(ctx, tx, resumeRecord{userID: userID, key: key}); err != nil {
		return err
	}
	current, err := scanResume(tx.QueryRowContext(ctx, "SELECT "+resumeColumns+" FROM playback_resume WHERE user_id=? AND rating_key=? AND release_id=?", userID, int64(key), releaseID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if matches != nil && !matches(current) {
		return nil
	}
	binding := ""
	if current.nzbHash != "" {
		binding = indexBinding(current.nzbHash, current.release.SelectedFileScope())
	}
	if err := saveIndexWith(ctx, tx, userID, key, releaseID, points, source, binding); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.freshMu.Lock()
	delete(s.fresh, resumeKey{userID, key})
	s.freshMu.Unlock()
	return nil
}

func saveIndexWith(ctx context.Context, exec resumeExecer, userID int64, key core.RatingKey, releaseID string, points []core.KeyframePoint, source core.KeyframeIndexSource, binding string) error {
	if len(points) == 0 || releaseID == "" {
		return nil
	}
	// Truncating an index drops tail keyframes, which invalidates exact
	// per-keyframe provenance (such as mp4_stss).
	persistedSource := persistedIndexSource(points, source)
	if len(points) > maxResumeKeyframes {
		points = points[:maxResumeKeyframes]
	}
	b, err := json.Marshal(points)
	if err != nil {
		return err
	}
	_, err = exec.ExecContext(ctx, `INSERT INTO playback_index(user_id,rating_key,release_id,points_json,source,file_binding) VALUES(?,?,?,?,?,?)
ON CONFLICT(user_id,rating_key,release_id) DO UPDATE SET points_json=excluded.points_json, source=excluded.source, file_binding=excluded.file_binding`, userID, int64(key), releaseID, string(b), string(persistedSource), binding)
	return err
}

func (s *resumeStore) loadIndex(ctx context.Context, userID int64, key core.RatingKey, releaseID string) ([]core.KeyframePoint, error) {
	points, _, err := s.loadIndexWithSource(ctx, userID, key, releaseID)
	return points, err
}

func (s *resumeStore) loadIndexWithSource(ctx context.Context, userID int64, key core.RatingKey, releaseID string, binding ...string) ([]core.KeyframePoint, core.KeyframeIndexSource, error) {
	query := `SELECT points_json, source FROM playback_index WHERE user_id=? AND rating_key=? AND release_id=?`
	args := []any{userID, int64(key), releaseID}
	if len(binding) > 0 {
		query += " AND file_binding=?"
		args = append(args, binding[0])
	}
	var raw, rawSource string
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&raw, &rawSource)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var points []core.KeyframePoint
	if err := json.Unmarshal([]byte(raw), &points); err != nil {
		return nil, "", err
	}
	source := persistedIndexSource(points, core.KeyframeIndexSource(rawSource))
	if len(points) > maxResumeKeyframes {
		points = points[:maxResumeKeyframes]
	}
	return points, source, nil
}

// FinishStartup performs optional orphan housekeeping after listening.
func (m *Manager) FinishStartup(ctx context.Context) {
	if m.resume != nil {
		m.resume.sweep(ctx)
	}
}
