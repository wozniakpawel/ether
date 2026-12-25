package localmedia

import (
	"context"
	"os"
	"path/filepath"
	"sync"

	"github.com/braedonsaunders/ether/internal/encguard"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
)

// RootLinkPaths combines connection mounts with the folder’s approved link mount.
func (s *Service) RootLinkPaths(ctx context.Context, root Root) scan.LinkPaths {
	var paths scan.LinkPaths
	if s.linkPaths != nil {
		paths = s.linkPaths(ctx, root.Path)
	}
	if root.LinkMount != "" && s.linkMountAllowed(root.LinkMount) {
		paths.Mounts = append(append([]string(nil), paths.Mounts...), root.LinkMount)
	}
	return paths
}

func (s *Service) linkResolver(ctx context.Context, root Root) scan.LinkResolver {
	folders := []string{root.Path}
	if roots, err := s.ListRoots(ctx, 0); err == nil {
		for _, other := range roots {
			folders = append(folders, other.Path)
		}
	}
	return scan.NewLinkResolver(folders, s.RootLinkPaths(ctx, root))
}

// fileOpener keeps ordinary reads rooted in their library and loads mount
// permissions only when a link needs them. Parts of a stacked or disc source
// reuse the same resolver.
func (s *Service) fileOpener(ctx context.Context, root Root) func(string) (*os.File, error) {
	links := sync.OnceValue(func() scan.LinkResolver {
		return s.linkResolver(ctx, root)
	})
	return func(full string) (*os.File, error) {
		if rel, err := filepath.Rel(root.Path, full); err == nil && filepath.IsLocal(rel) {
			if library, err := os.OpenRoot(root.Path); err == nil {
				f, err := encguard.KeepOpen(library.Open(rel))
				_ = library.Close()
				if err == nil {
					return f, nil
				}
			}
		}
		return links().Open(full)
	}
}
