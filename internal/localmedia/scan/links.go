package scan

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/encguard"
)

// LinkPaths describes the additional folders a root's links may reach.
// Translate is called with the path of a link and its raw target when
// the target cannot be reached through the native filesystem.
type LinkPaths struct {
	Mounts    []string
	Translate func(link, target string) (string, bool)
}

type linkRoot struct {
	path string
	real string
}

// LinkResolver holds the allowed folders for one filesystem operation.
type LinkResolver struct {
	roots     []linkRoot
	translate func(link, target string) (string, bool)
}

func NewLinkResolver(roots []string, paths LinkPaths) LinkResolver {
	r := LinkResolver{translate: paths.Translate}
	seen := make(map[string]bool)
	for _, name := range append(append([]string(nil), roots...), paths.Mounts...) {
		name, err := filepath.Abs(name)
		if err != nil || seen[name] {
			continue
		}
		seen[name] = true
		if real, err := filepath.EvalSymlinks(name); err == nil {
			r.roots = append(r.roots, linkRoot{path: name, real: real})
		}
	}
	return r
}

// scope names the allowed folders and where they lead.
func (r LinkResolver) scope() string {
	var b strings.Builder
	for _, root := range r.roots {
		b.WriteString(root.path + "\x00" + root.real + "\x00")
	}
	return b.String()
}

// ErrLinkOutside marks a link that leads outside all allowed folders.
var ErrLinkOutside = errors.New("link target is outside the allowed folders")

func (r LinkResolver) Resolve(name string) (string, error) {
	real, err := r.ResolveForScan(name)
	if err != nil {
		return "", err
	}
	return real, nil
}

// ResolveForScan also returns the destination of a rejected link for reporting.
// Only a successful result may be used as a file path.
func (r LinkResolver) ResolveForScan(name string) (string, error) {
	name, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	for depth := 0; depth < 40; depth++ {
		real, err := filepath.EvalSymlinks(name)
		if err == nil {
			if _, _, ok := r.locate(real, true); !ok {
				err = ErrLinkOutside
			} else if filepath.Separator != '\\' || !isJunction(real) {
				return real, nil
			} else {
				// EvalSymlinks can leave Windows junctions unresolved.
				name = real
				err = ErrLinkOutside
			}
		}
		mapped, ok := r.translatePath(name)
		if !ok {
			return real, err
		}
		name = mapped
	}
	return "", ErrLinkOutside
}

func (run *scanRun) skipLink(rel, resolved string, err error) {
	run.sum.RecordSkippedLink(rel, resolved, err)
}

// RecordSkippedLink adds a rejected link and its reason to the scan summary.
func (sum *Summary) RecordSkippedLink(rel, resolved string, err error) {
	sum.SkippedLinks = append(sum.SkippedLinks, rel)
	if errors.Is(err, ErrLinkOutside) && resolved != "" {
		sum.RejectedLinkTargets = append(sum.RejectedLinkTargets, resolved)
	}
	if errors.Is(err, fs.ErrNotExist) {
		sum.BrokenLinkCount++
	}
}

func (r LinkResolver) locate(name string, canonical bool) (linkRoot, string, bool) {
	var best linkRoot
	var bestRel string
	for _, root := range r.roots {
		base := root.path
		if canonical {
			base = root.real
		}
		rel, err := filepath.Rel(base, name)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		bestBase := best.path
		if canonical {
			bestBase = best.real
		}
		if len(base) > len(bestBase) {
			best, bestRel = root, rel
		}
	}
	return best, bestRel, best.path != ""
}

// translatePath finds a link component through os.Root before interpreting
// its target. The remaining components are relative to the translated link.
func (r LinkResolver) translatePath(name string) (string, bool) {
	base, rel, ok := r.locate(name, false)
	folder := base.path
	if !ok {
		base, rel, ok = r.locate(name, true)
		folder = base.real
	}
	if !ok || rel == "." {
		return "", false
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		return "", false
	}
	defer root.Close()
	parts := strings.Split(rel, string(filepath.Separator))
	for i := range parts {
		prefix := filepath.Join(parts[:i+1]...)
		info, err := root.Lstat(prefix)
		if err != nil {
			break
		}
		if !IsLink(info.Mode()) {
			continue
		}
		target, err := root.Readlink(prefix)
		if err != nil {
			continue
		}
		tail := filepath.Join(parts[i+1:]...)
		if r.translate != nil {
			if mapped, ok := r.translate(filepath.Join(base.path, prefix), target); ok {
				return filepath.Join(mapped, tail), true
			}
		}
		if !filepath.IsAbs(target) {
			// A drive-relative or volume-rooted path has no portable base.
			if filepath.VolumeName(target) != "" || strings.HasPrefix(target, string(filepath.Separator)) {
				return "", false
			}
			target = filepath.Join(folder, filepath.Dir(prefix), target)
		}
		// Follow an intermediate link when it leads into an approved
		// folder. This also handles native Windows directory junctions.
		if _, _, ok := r.locate(target, false); ok {
			return filepath.Join(target, tail), true
		}
		if _, _, ok := r.locate(target, true); ok {
			return filepath.Join(target, tail), true
		}
	}
	return "", false
}

func isJunction(name string) bool {
	info, err := os.Lstat(name)
	if err != nil || info.Mode()&fs.ModeIrregular == 0 {
		return false
	}
	_, err = os.Readlink(name)
	return err == nil
}

// IsLink includes directory junctions reported as reparse points on Windows.
func IsLink(mode fs.FileMode) bool {
	return mode&fs.ModeSymlink != 0 || filepath.Separator == '\\' && mode&fs.ModeIrregular != 0
}

// Open resolves a link then opens it relative to an allowed root so a
// concurrent link change cannot redirect the open outside that folder.
func (r LinkResolver) Open(name string) (*os.File, error) {
	real, err := r.Resolve(name)
	if err != nil {
		return nil, err
	}
	base, rel, ok := r.locate(real, true)
	if !ok {
		return nil, ErrLinkOutside
	}
	root, err := os.OpenRoot(base.real)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return encguard.KeepOpen(root.Open(rel))
}
