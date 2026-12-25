package scan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"time"
)

func readDirOS(abs string) ([]os.DirEntry, error) {
	f, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	var raw []os.DirEntry
	for {
		chunk, rerr := f.ReadDir(1000)
		raw = append(raw, chunk...)
		if rerr != nil {
			_ = f.Close()
			if errors.Is(rerr, io.EOF) {
				return raw, nil
			}
			return nil, rerr
		}
	}
}

// listAndDiff reads one directory, diffs it, records its fingerprint, and
// returns its subdirectories.
func (run *scanRun) listAndDiff(ctx context.Context, rel, diskRel, abs string, dirInfo os.FileInfo, priorFP DirFingerprint, haveFP, canSkip bool, knownSubs []string, childAncestors []FileKey) ([]subDir, error) {
	s := run.s
	run.pendingInDir = 0
	release := s.acquire(run.device, run.class)
	readFn := readDirOS
	if s.readDirFn != nil {
		readFn = s.readDirFn
	}
	raw, err := readFn(abs)
	release()
	if err != nil {
		if !errors.Is(err, fs.ErrPermission) {
			if offline, oerr := run.checkOffline(); oerr != nil || offline {
				return nil, oerr
			}
		}
		run.sum.Incomplete = true
		return nil, nil // leave the directory inventory alone
	}
	sort.Slice(raw, func(i, j int) bool { return raw[i].Name() < raw[j].Name() })

	fp := DirFingerprint{ModTime: dirInfo.ModTime(), EntryCount: len(raw)}
	if runtime.GOOS == "windows" {
		// A case-only rename can leave the parent mtime unchanged, and
		// statting the old spelling can still succeed. Compare the exact
		// names from the sorted listing before skipping the per-file work.
		hash := sha256.New()
		for _, entry := range raw {
			_, _ = io.WriteString(hash, entry.Name())
			// NUL separates names and cannot occur in a directory entry.
			_, _ = io.WriteString(hash, "\x00")
		}
		fp.NamesHash = hex.EncodeToString(hash.Sum(nil))
		if canSkip && fp.EntryCount == priorFP.EntryCount && fp.NamesHash == priorFP.NamesHash {
			return run.skipDirectory(knownSubs, childAncestors), nil
		}
	}

	// A full walk that finds differences under an unmoved fingerprint
	// proves directory times unreliable on this root.
	fingerprintMoved := !haveFP || !priorFP.ModTime.Equal(fp.ModTime) || priorFP.EntryCount != fp.EntryCount || priorFP.NamesHash != fp.NamesHash

	ign := run.ignoresFor(rel, diskRel)
	indexed := run.indexedDirs[rel]

	prior, err := s.State.Files(run.root.ID, rel)
	if err != nil {
		return nil, err
	}
	priorByKey := make(map[string]Entry, len(prior))
	for _, p := range prior {
		priorByKey[p.RelPath] = p
	}
	seen := make(map[string]bool, len(prior))
	presentSubs := make(map[string]bool)
	var subs []subDir
	var changedHere []Entry
	dirChanged := false
	dirIncomplete := false

	currentFiles := 0
	hasLinks := false
	for _, de := range raw {
		name := de.Name()
		if isClutter(name) || isPartialName(name) {
			continue
		}
		childRel := joinRel(rel, normName(name))
		childDiskRel := joinRel(diskRel, name)
		childAbs := filepath.Join(abs, name)
		if _, ok := indexed[childRel]; ok && run.managed {
			seen[childRel] = true // already compared with the manager's list
			continue
		}
		isDir := de.IsDir()
		var linkTarget string
		if IsLink(de.Type()) {
			hasLinks = true
			if e, ok := run.unchangedLink(childRel, childDiskRel, childAbs, priorByKey); ok && !ign.ignored(childRel, false) {
				currentFiles++
				if err := run.noteSeen(e, priorByKey, seen, &dirChanged, &changedHere); err != nil || run.offline {
					return nil, err
				}
				continue
			}
			run.sum.linksFollowed++
			resolved, err := run.links.ResolveForScan(childAbs)
			if err != nil {
				run.skipLink(childRel, resolved, err)
				if !errors.Is(err, ErrLinkOutside) {
					dirIncomplete = true
				}
				_, managed := indexed[childRel]
				seen[childRel], presentSubs[childRel] = !managed, true
				continue
			}
			linkTarget = resolved
			if st, serr := os.Stat(resolved); serr == nil && st.IsDir() {
				isDir = true
			}
		}
		if ign.ignored(childRel, isDir) {
			continue
		}
		if isDir {
			statAbs := childAbs
			if linkTarget != "" {
				statAbs = linkTarget
			}
			isDisc, discUnreadable := discDirStatus(statAbs)
			if isDisc {
				e, serr := run.entryFor(childRel, childDiskRel, statAbs, Disc)
				if serr != nil {
					dirIncomplete = true
					seen[childRel] = true
					continue
				}
				if err := run.noteSeen(e, priorByKey, seen, &dirChanged, &changedHere); err != nil || run.offline {
					return nil, err
				}
				currentFiles++
				continue
			}
			if discUnreadable {
				if p, ok := priorByKey[childRel]; ok && p.Kind == Disc {
					seen[childRel] = true
					dirIncomplete = true
					continue
				}
			}
			// Loop detection: a directory whose key is already an ancestor.
			if st, serr := os.Stat(statAbs); serr == nil {
				k := fileKeyOf(statAbs, st)
				if !k.IsZero() && keyIn(k, childAncestors) {
					run.sum.SkippedLinks = append(run.sum.SkippedLinks, childRel)
					continue
				}
			}
			presentSubs[childRel] = true
			subs = append(subs, subDir{rel: childRel, diskRel: childDiskRel, abs: statAbs, ancestors: childAncestors})
			continue
		}
		kind := kindOf(name)
		if kind == Other {
			continue
		}
		if linkTarget != "" {
			childAbs = linkTarget
		}
		if own, err := run.unlisted(ctx, childRel, childDiskRel, kind); err != nil {
			return nil, err
		} else if !own {
			continue
		}
		e, serr := run.entryFor(childRel, childDiskRel, childAbs, kind)
		if serr != nil {
			dirIncomplete = true
			_, managed := indexed[childRel]
			seen[childRel] = !managed
			if !errors.Is(serr, fs.ErrNotExist) {
				if !errors.Is(serr, fs.ErrPermission) {
					if offline, oerr := run.checkOffline(); oerr != nil || offline {
						return nil, oerr
					}
				}
			}
			continue
		}
		currentFiles++
		if err := run.noteSeen(e, priorByKey, seen, &dirChanged, &changedHere); err != nil || run.offline {
			return nil, err
		}
	}
	for rel, file := range indexed {
		if run.managed {
			seen[rel] = true
		}
		if seen[rel] || ign.ignored(rel, false) {
			continue
		}
		kind := kindOf(path.Base(rel))
		if kind != Video && kind != Disc && kind != Strm {
			continue
		}
		disk := joinRel(diskRel, path.Base(rel))
		e := Entry{RootID: run.root.ID, RelPath: rel, DiskRelPath: disk, Kind: kind, Size: file.IndexedSize, Unreadable: true}
		if old, ok := priorByKey[rel]; ok {
			e.DiskRelPath = entryDiskPath(old)
			if old.IndexKey == file.IndexKey && old.Size > 0 && (e.Size == 0 || e.Size == old.Size) {
				e.Size, e.Key, e.ModTime = old.Size, old.Key, old.ModTime
			}
		}
		if err := run.noteSeen(e, priorByKey, seen, &dirChanged, &changedHere); err != nil || run.offline {
			return nil, err
		}
	}

	// Missing: recorded here, not seen. Pair with adds from this directory
	// first (the common rename), then the bounded cross-directory window.
	var missingHere []Entry
	for _, p := range prior {
		if !seen[p.RelPath] {
			missingHere = append(missingHere, p)
		}
	}
	var vanishedSubs []string
	for _, ks := range knownSubs {
		if !presentSubs[ks] {
			vanishedSubs = append(vanishedSubs, ks)
		}
	}
	if len(missingHere) > 0 || len(vanishedSubs) > 0 {
		if offline, oerr := run.checkOffline(); oerr != nil || offline {
			return nil, oerr
		}
	}
	if len(missingHere) > 0 {
		dirChanged = true
	}
	if err := run.reconcileDirectory(ctx, changedHere, missingHere, priorByKey); err != nil {
		return nil, err
	}
	// Vanished subdirectories: their recorded files go Missing.
	for _, ks := range vanishedSubs {
		dirChanged = true
		if err := run.emitMissingTree(ctx, ks); err != nil {
			return nil, err
		}
	}
	if dirChanged && haveFP && !fingerprintMoved {
		run.sum.Status.DirTimesUnreliable = true
		run.force = true
	}
	run.sum.FilesSeen += int64(currentFiles)
	run.sum.Incomplete = run.sum.Incomplete || dirIncomplete
	// While anything here is still settling or unreadable, keep the old
	// fingerprint so the next scan lists this directory again.
	if run.pendingInDir == 0 && !dirIncomplete {
		// A link can change on its mount without touching this directory.
		if hasLinks {
			fp.ModTime = time.Time{}
		}
		if diskRel != rel {
			fp.DiskRel = diskRel
		}
		if err := s.Sink.DirSeen(run.root.ID, rel, fp); err != nil {
			return nil, err
		}
	}
	return subs, nil
}

// unchangedLink reads the file behind a link on every scan and returns its
// entry when it is still the recorded one: same file key, size and time.
// Following every folder of an unchanged link again made up most of a poll.
// Anything else, a link that cannot be read included, takes the full check.
func (run *scanRun) unchangedLink(rel, diskRel, abs string, prior map[string]Entry) (Entry, bool) {
	p, known := prior[rel]
	if !run.linksChecked || !known || p.Kind == Disc || p.Key.IsZero() || p.Kind != kindOf(path.Base(diskRel)) {
		return Entry{}, false
	}
	e, err := run.entryFor(rel, diskRel, abs, p.Kind)
	if err != nil || e.Key != p.Key || e.Size != p.Size || !e.ModTime.Equal(p.ModTime) || e.DiskRelPath != p.DiskRelPath {
		return Entry{}, false
	}
	return e, true
}

// noteSeen compares a current entry with its prior record.
func (run *scanRun) noteSeen(e Entry, priorByKey map[string]Entry, seen map[string]bool, dirChanged *bool, changed *[]Entry) error {
	seen[e.RelPath] = true
	p, known := priorByKey[e.RelPath]
	e.IndexedFile = run.indexedDirs[slashClean(path.Dir(e.RelPath))][e.RelPath]
	sameListing := known && !p.version().Changed(e.version()) && p.Kind == e.Kind && p.DiskRelPath == e.DiskRelPath
	// The file on disk counts, also when Arr reports another size: a tool may
	// have converted it. It is held back only while it is still being written.
	if e.DiffersFromIndex() && !e.Unreadable && (!sameListing || p.Unreadable) && !run.settled(e) {
		e.Unreadable = true
		run.pendingInDir++
		run.sum.Pending = append(run.sum.Pending, e)
	}
	if sameListing && p.IndexRevision == e.IndexRevision && (e.IndexRevision == "" || p.Unreadable == e.Unreadable) {
		return nil
	}
	if known && run.sum.Status.SameStorage && !e.VerifiedRootVolume && p.Key.SameIndexOnDifferentVolume(e.Key) {
		// The root may have remounted after the scan started. Verify the
		// new volume before applying the same-index exception.
		if offline, err := run.checkOffline(); offline || err != nil {
			return err
		}
		e.VerifiedRootVolume = e.Key.Volume == run.sum.Status.FileKeyVolume
	}
	if known && e.volumeOnlyChangeFrom(p) && p.IndexRevision == e.IndexRevision && p.Unreadable == e.Unreadable {
		*changed = append(*changed, e)
		return nil
	}
	*dirChanged = *dirChanged || !sameListing && (e.IndexRevision == "" || !e.Unreadable && !e.DiffersFromIndex())
	if e.IndexRevision != "" || run.settled(e) {
		// Save a baseline on local storage while the source still exists.
		// A later copy has a different file key and may outlive this path.
		if _, ok := run.s.State.(contentIdentityState); ok && e.IndexRevision == "" && !run.sum.Status.DeferMediaProbe && e.canSample() {
			run.sampleEntry(&e, false)
		}
		*changed = append(*changed, e)
	} else {
		run.pendingInDir++
		run.sum.Pending = append(run.sum.Pending, e)
	}
	return nil
}

// sampleEntry gathers optional evidence for a move. An unreadable sample
// leaves reconciliation free to use the listing and file key.
func (run *scanRun) sampleEntry(e *Entry, plausibleMove bool) {
	abs := filepath.Join(run.root.Path, filepath.FromSlash(entryDiskPath(*e)))
	release := run.s.acquire(run.device, run.class)
	defer release()
	f, err := run.links.Open(abs)
	if err != nil {
		return
	}
	defer f.Close()
	if !plausibleMove {
		// A local root can contain a nested mount or link to deferred storage.
		info, err := f.Stat()
		if err != nil || !run.localSampleVolume(f, fileKeyOf(abs, info).Volume) {
			return
		}
	}
	sample, err := sampleContent(f, abs, *e)
	if err != nil {
		return
	}
	e.ContentSample = sample
}

// DiffersFromIndex reports a file that is no longer the one Arr described, so
// Arr's media facts don't apply to it.
func (e Entry) DiffersFromIndex() bool {
	return e.IndexedSize > 0 && e.IndexedSize != e.Size && e.Kind != Disc
}

func (e Entry) canSample() bool {
	return e.Size > 0 && (e.Kind == Video || e.Kind == Strm || e.Kind == Disc)
}

func (run *scanRun) localSampleVolume(f *os.File, volume uint64) bool {
	if local, ok := run.sampleVolumes[volume]; ok {
		return local
	}
	local := !storageFor(f).volatile
	if volume != 0 {
		if run.sampleVolumes == nil {
			run.sampleVolumes = make(map[uint64]bool)
		}
		run.sampleVolumes[volume] = local
	}
	return local
}

// Sample the start, middle and end. Including size in the lookup keeps
// short, identical headers from matching files of different lengths.
func sampleContent(f *os.File, abs string, e Entry) (string, error) {
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() || st.Size() != e.Size || !st.ModTime().Equal(e.ModTime) || e.Key.ReplacedBy(fileKeyOf(abs, st)) {
		return "", errors.New("file changed before sampling")
	}
	const span = 16 * 1024
	length := min(e.Size, span)
	buf := make([]byte, int(length))
	hash := sha256.New()
	if e.Size <= 3*span {
		if _, err := io.CopyN(hash, f, e.Size); err != nil {
			return "", err
		}
	} else {
		for _, offset := range []int64{0, (e.Size - length) / 2, e.Size - length} {
			if _, err := f.ReadAt(buf, offset); err != nil {
				return "", err
			}
			_, _ = hash.Write(buf)
		}
	}
	after, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !os.SameFile(st, after) || st.Size() != after.Size() || !st.ModTime().Equal(after.ModTime()) {
		return "", errors.New("file changed while sampling")
	}
	return "sha256-v1:" + hex.EncodeToString(hash.Sum(nil)), nil
}

func sameContent(a, b Entry) bool {
	return a.Kind == b.Kind && a.Size == b.Size && a.ContentSample != "" && a.ContentSample == b.ContentSample
}

func (e Entry) rekeys(p Entry) bool {
	return e.VerifiedRootVolume && p.Key.SameIndexOnDifferentVolume(e.Key)
}

func (e Entry) volumeOnlyChangeFrom(p Entry) bool {
	return e.rekeys(p) && p.Size == e.Size && p.ModTime.Equal(e.ModTime) && p.Kind == e.Kind && p.DiskRelPath == e.DiskRelPath
}

func (e Entry) version() FileVersion {
	return FileVersion{Size: e.Size, ModTime: e.ModTime, Key: e.Key}
}

// settled reports whether a file stopped changing long enough ago and is no
// longer growing since the previous observation.
func (run *scanRun) settled(e Entry) bool {
	s := run.s
	key := e.RootID + "\x00" + e.RelPath
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	prev, wasPending := s.pending[key]
	changed := wasPending && prev.version.Changed(e.version())
	observed := run.now
	if wasPending && !changed {
		observed = prev.observed
	}
	// A clock ahead of Ether must not keep a file pending forever.
	// In that case, give the observed version a full quiet period.
	quietSince := e.ModTime
	if quietSince.After(observed) {
		quietSince = observed
	}
	if !changed && !quietSince.After(run.now.Add(-s.settleAge())) {
		delete(s.pending, key)
		return true
	}
	if !wasPending || changed {
		if s.pending == nil {
			s.pending = make(map[string]pendingSample)
		}
		s.pending[key] = pendingSample{version: e.version(), observed: observed}
		run.sum.Recheck = append(run.sum.Recheck, e)
	}
	return false
}

func (run *scanRun) entryFor(rel, diskRel, abs string, kind Kind) (Entry, error) {
	release := run.s.acquire(run.device, run.class)
	st, err := os.Stat(abs)
	if err != nil {
		release()
		return Entry{}, err
	}
	key := fileKeyOf(abs, st)
	release()
	size := st.Size()
	mod := st.ModTime()
	if st.IsDir() {
		size = 0
		if kind == Disc {
			mod = discModTime(abs, mod)
		}
	}
	return Entry{
		RootID: run.root.ID, RelPath: rel, DiskRelPath: diskRel,
		Size: size, ModTime: mod, Kind: kind,
		Key: key, VerifiedRootVolume: run.sum.Status.SameStorage && key.Volume != 0 && key.Volume == run.sum.Status.FileKeyVolume,
		Unreadable: run.indexedDirs[slashClean(path.Dir(rel))][rel].IndexRevision != "" &&
			(st.Mode().Perm()&0444 == 0 || !st.Mode().IsRegular() && !(kind == Disc && st.IsDir())),
	}, nil
}

// discModTime returns the newest mtime among the disc root and its BDMV/VIDEO_TS
// subfolders so an in-progress rip into BDMV/STREAM isn't emitted early.
func discModTime(abs string, base time.Time) time.Time {
	latest := base
	for _, sub := range []string{"BDMV", filepath.Join("BDMV", "STREAM"), "VIDEO_TS"} {
		if st, err := os.Stat(filepath.Join(abs, sub)); err == nil && st.ModTime().After(latest) {
			latest = st.ModTime()
		}
	}
	return latest
}

func keyIn(k FileKey, list []FileKey) bool {
	for _, x := range list {
		if x == k {
			return true
		}
	}
	return false
}

func discDirStatus(abs string) (isDisc bool, unreadable bool) {
	for _, name := range []string{"BDMV", "VIDEO_TS"} {
		st, err := os.Stat(filepath.Join(abs, name))
		if err == nil && st.IsDir() {
			return true, false
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			unreadable = true
		}
	}
	return false, unreadable
}

func isDiscDir(abs string) bool {
	isDisc, _ := discDirStatus(abs)
	return isDisc
}
