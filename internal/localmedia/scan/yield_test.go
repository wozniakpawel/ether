package scan

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"testing"
)

// managerList is a folder manager's list of one film a directory.
type managerList struct {
	dirs  []string
	reads map[string]int
}

func (l *managerList) film(dir string) IndexedFile {
	return IndexedFile{IndexKey: dir, IndexRevision: "1", IndexedSize: 4, DiskRelPath: dir + "/film.mkv"}
}

func (l *managerList) Page(_ context.Context, dir, after string, _ int) ([]IndexedEntry, error) {
	if rel := dir + "/film.mkv"; slices.Contains(l.dirs, dir) && rel > after {
		l.reads[dir]++
		return []IndexedEntry{{RelPath: rel, IndexedFile: l.film(dir)}}, nil
	}
	return nil, nil
}

func (l *managerList) Directory(_ context.Context, dir string) (map[string]IndexedFile, error) {
	if !slices.Contains(l.dirs, dir) {
		return nil, nil
	}
	l.reads[dir]++
	return map[string]IndexedFile{dir + "/film.mkv": l.film(dir)}, nil
}

func (l *managerList) NextDirectory(_ context.Context, after string) (string, bool, error) {
	i, found := slices.BinarySearch(l.dirs, after)
	if found {
		i++
	}
	if i == len(l.dirs) {
		return "", false, nil
	}
	return l.dirs[i], true, nil
}

func (l *managerList) Record(_ context.Context, rel string) (IndexedFile, error) {
	if dir := path.Dir(rel); slices.Contains(l.dirs, dir) {
		return l.film(dir), nil
	}
	return IndexedFile{}, nil
}
func (l *managerList) Unique(context.Context, string) (bool, error) { return true, nil }
func (l *managerList) OnDisk(_ context.Context, disk string) (bool, error) {
	return slices.Contains(l.dirs, path.Dir(disk)), nil
}

// Somebody waits again and again while a scan goes through a manager's list. It
// makes room each time, goes on where it was, and comes to its end.
func TestScanThatMakesRoomGoesOnInTheList(t *testing.T) {
	root := t.TempDir()
	list := &managerList{reads: map[string]int{}}
	for i := range 60 {
		dir := fmt.Sprintf("Film %02d", i)
		list.dirs = append(list.dirs, dir)
		writeOld(t, filepath.Join(root, dir, "film.mkv"), "film")
	}
	s := newScanner(newMemState(), root)
	s.IndexedSource = func(context.Context) IndexedSource { return list }
	s.IndexedOnly = func(context.Context) bool { return true }
	asked := 0
	s.Yield = func(context.Context) bool { asked++; return asked%8 == 0 }
	var rest *Rest
	s.Resume = func(context.Context) *Rest { return rest }
	var all Summary
	for part := 1; ; part++ {
		sum, err := s.ScanRoot(t.Context(), "r1")
		if err != nil {
			t.Fatal(err)
		}
		sum.Merge(all)
		if all = sum; !sum.Interrupted {
			break
		}
		if rest = sum.Rest; !rest.InList() || part > 60 {
			t.Fatalf("part %d of the scan: %+v", part, rest)
		}
		all.Interrupted = false
	}
	if all.FilesSeen != 60 {
		t.Errorf("%d of 60 films seen", all.FilesSeen)
	}
	for _, dir := range list.dirs {
		if n := list.reads[dir]; n != 1 {
			t.Fatalf("%s was read %d times", dir, n)
		}
	}
}
