package scan

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// reconcileIndexedFolders checks the paths supplied by the folder manager.
// Previously indexed directories come from the database so removals can
// be reconciled even after Arr drops the last file in a directory.
func (run *scanRun) reconcileIndexedFolders(ctx context.Context, onlyDir string) error {
	if run.dirs != nil && run.indexedSource != nil {
		for _, dir := range run.dirs {
			if dir < run.listAt {
				continue
			}
			run.listAt = dir
			if err := run.waitGate(ctx); err != nil {
				return err
			}
			if err := run.reconcileStreamedDirectory(ctx, dir); err != nil || run.offline {
				return err
			}
		}
		return nil
	}
	if run.indexedSource != nil {
		return run.reconcileStreamedFolders(ctx, onlyDir)
	}
	dirs := slices.Sorted(maps.Keys(run.indexedDirs))
	for _, dir := range dirs {
		if onlyDir != "" && dir != onlyDir && !strings.HasPrefix(dir, onlyDir+"/") {
			continue
		}
		if dir < run.listAt {
			continue
		}
		run.listAt = dir
		if err := run.waitGate(ctx); err != nil {
			return err
		}
		if err := run.reconcileIndexedDirectory(ctx, dir); err != nil || run.offline {
			return err
		}
	}
	return nil
}

// listed reports a file in a folder that is gone while its manager still lists
// it there. Quick scans show such a file as unreadable, and so does a walk.
func (run *scanRun) listed(ctx context.Context, e Entry) (bool, error) {
	if !run.managed || e.IndexRevision == "" {
		return false, nil
	}
	file, err := run.indexedSource.Record(ctx, e.RelPath)
	return file.IndexRevision != "", err
}

// unlisted counts a video that the folder manager doesn't list. It reports
// false for one the manager lists under another name.
func (run *scanRun) unlisted(ctx context.Context, rel, diskRel string, kind Kind) (bool, error) {
	if !run.managed || kind != Video && kind != Disc && kind != Strm {
		return true, nil
	}
	if other, err := run.indexedSource.OnDisk(ctx, diskRel); err != nil || other {
		return false, err
	}
	run.sum.Unlisted++
	if run.sum.FirstUnlisted == "" {
		run.sum.FirstUnlisted = rel
	}
	return true, nil
}

// dropped looks at a file that the manager no longer lists. It stays while it is
// there; one that the manager now lists under another name has moved.
func (run *scanRun) dropped(ctx context.Context, entry Entry) (stays bool, err error) {
	disk := entryDiskPath(entry)
	if run.indexedSource != nil {
		if renamed, err := run.indexedSource.OnDisk(ctx, disk); renamed || err != nil {
			return false, err
		}
	}
	if _, err := os.Lstat(filepath.Join(run.root.Path, filepath.FromSlash(disk))); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return true, nil
}

// noteDropped keeps such a file as one that nobody manages. If it can't be read
// now, everything stays as it is.
func (run *scanRun) noteDropped(entry Entry, byPath map[string]Entry, seen map[string]bool, dirty *bool, changed *[]Entry) error {
	abs, err := run.links.Resolve(filepath.Join(run.root.Path, filepath.FromSlash(entryDiskPath(entry))))
	if err == nil {
		var own Entry
		if own, err = run.entryFor(entry.RelPath, entryDiskPath(entry), abs, entry.Kind); err == nil {
			run.sum.Dropped = append(run.sum.Dropped, own)
			return run.noteSeen(own, byPath, seen, dirty, changed)
		}
	}
	run.sum.Incomplete = true
	return nil
}

type nextIndexedDirState interface {
	NextIndexedDirectory(rootID, after string) (string, bool, error)
}

func (run *scanRun) loadIndexedDir(ctx context.Context, dir string) error {
	clear(run.indexedDirs)
	files, err := run.indexedSource.Directory(ctx, dir)
	if len(files) > 0 {
		run.indexedDirs[dir] = files
	}
	return err
}

type indexedFilePageState interface {
	IndexedFilePage(rootID, dir, after string, limit int) ([]Entry, error)
}

func (run *scanRun) reconcileStreamedFolders(ctx context.Context, onlyDir string) error {
	state, _ := run.s.State.(nextIndexedDirState)
	for dir := max(onlyDir, run.listAt); ; {
		run.listAt = dir
		if onlyDir == "" || dir == onlyDir || strings.HasPrefix(dir, onlyDir+"/") {
			if err := run.waitGate(ctx); err != nil {
				return err
			}
			if err := run.reconcileStreamedDirectory(ctx, dir); err != nil || run.offline {
				return err
			}
		}
		current, exists, err := run.indexedSource.NextDirectory(ctx, dir)
		if err != nil {
			return err
		}
		if state != nil {
			previous, found, err := state.NextIndexedDirectory(run.root.ID, dir)
			if err != nil {
				return err
			}
			if found && (!exists || previous < current) {
				current, exists = previous, true
			}
		}
		if !exists {
			return nil
		}
		dir = current
	}
}

// Merge the staged and saved listings over the same key range. Even a flat
// library is reconciled in fixed windows. The ordinary move buffer still runs
// across windows and the stable Arr key can find a move outside this window.
func (run *scanRun) reconcileStreamedDirectory(ctx context.Context, dir string) error {
	state, ok := run.s.State.(indexedFilePageState)
	if !ok {
		if err := run.loadIndexedDir(ctx, dir); err != nil {
			return err
		}
		return run.reconcileIndexedDirectory(ctx, dir)
	}
	const limit = 512
	for after := ""; ; {
		files, err := run.indexedSource.Page(ctx, dir, after, limit)
		if err != nil {
			return err
		}
		prior, err := state.IndexedFilePage(run.root.ID, dir, after, limit)
		if err != nil {
			return err
		}
		if len(files) == 0 && len(prior) == 0 {
			return nil
		}
		end := ""
		if len(files) == limit {
			end = files[len(files)-1].RelPath
		}
		if len(prior) == limit && (end == "" || prior[len(prior)-1].RelPath < end) {
			end = prior[len(prior)-1].RelPath
		}
		window := make(map[string]IndexedFile, len(files))
		for _, file := range files {
			if end != "" && file.RelPath > end {
				break
			}
			window[file.RelPath] = file.IndexedFile
		}
		for i, e := range prior {
			if end != "" && e.RelPath > end {
				prior = prior[:i]
				break
			}
		}
		clear(run.indexedDirs)
		run.indexedDirs[dir] = window
		if err := run.reconcileIndexedEntries(ctx, dir, prior); err != nil || run.offline || end == "" {
			return err
		}
		after = end
	}
}

func (run *scanRun) reconcileIndexedDirectory(ctx context.Context, dir string) error {
	prior, err := run.s.State.Files(run.root.ID, dir)
	if err != nil {
		return err
	}
	return run.reconcileIndexedEntries(ctx, dir, prior)
}

func (run *scanRun) reconcileIndexedEntries(ctx context.Context, dir string, prior []Entry) error {
	byPath := make(map[string]Entry, len(prior))
	for _, entry := range prior {
		byPath[entry.RelPath] = entry
	}
	var changed, missing []Entry
	seen := make(map[string]bool)
	dirty := false
	files := run.indexedDirs[dir]
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		file := files[rel]
		kind := kindOf(path.Base(rel))
		if kind != Video && kind != Disc && kind != Strm {
			continue
		}
		disk := file.DiskRelPath
		if disk == "" {
			disk = rel
		}
		if !filepath.IsLocal(filepath.FromSlash(disk)) || run.ignoresFor(dir, slashClean(path.Dir(disk))).ignored(rel, false) {
			continue
		}
		if old, ok := byPath[rel]; ok && old.IndexRevision == file.IndexRevision && old.DiskRelPath == disk &&
			file.Reused && !old.Unreadable {
			seen[rel] = true
			run.sum.FilesSeen++
			continue
		}
		entry := Entry{RootID: run.root.ID, RelPath: rel, DiskRelPath: disk, Kind: kind, Size: file.IndexedSize, Unreadable: true}
		if abs, err := run.links.Resolve(filepath.Join(run.root.Path, filepath.FromSlash(disk))); err == nil {
			if observed, err := run.entryFor(rel, disk, abs, kind); err == nil {
				entry = observed
			}
		}
		if old, ok := byPath[rel]; entry.Unreadable && ok && old.IndexKey == file.IndexKey &&
			(entry.Size == old.Size || entry.Size == 0) {
			entry.Size, entry.Key, entry.ModTime = old.Size, old.Key, old.ModTime
		}
		if err := run.noteSeen(entry, byPath, seen, &dirty, &changed); err != nil || run.offline {
			return err
		}
		run.sum.FilesSeen++
	}
	for _, entry := range prior {
		if seen[entry.RelPath] || entry.IndexRevision == "" {
			continue
		}
		stays, err := run.dropped(ctx, entry)
		if err != nil {
			return err
		}
		if !stays {
			missing = append(missing, entry)
			continue
		}
		if run.offline {
			return nil
		}
		if err := run.noteDropped(entry, byPath, seen, &dirty, &changed); err != nil || run.offline {
			return err
		}
	}
	if len(missing) > 0 {
		if offline, err := run.checkOffline(); offline || err != nil {
			return err
		}
	}
	return run.reconcileDirectory(ctx, changed, missing, byPath)
}
