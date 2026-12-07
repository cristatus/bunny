package installer

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cristatus/bunny/internal/paths"
	"github.com/cristatus/bunny/internal/state"
)

// SyncLinks makes each configured path a link to its package's install
// directory while the package is installed, and removes the link once it is
// not. It rebuilds from state and config like SyncCurrent. A path that holds
// anything but a link into this package's install directory is not bunny's:
// it is reported and left alone.
func SyncLinks(p *paths.Paths, st *state.State, links map[string]string) error {
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(links)) {
		if err := syncLink(p, st, id, links[id]); err != nil {
			errs = append(errs, fmt.Errorf("links.%s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

func syncLink(p *paths.Paths, st *state.State, id, link string) error {
	if insideRoot(p.Root, link) {
		return fmt.Errorf("%s is inside bunny's root", link)
	}
	if info, err := os.Lstat(link); err == nil {
		if info.Mode()&os.ModeSymlink == 0 || !p.OwnsLink(id, link) {
			return fmt.Errorf("%s is not a link bunny made", link)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if !st.IsInstalled(id) {
		if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	target := p.AppDir(id)
	if current, err := os.Readlink(link); err == nil && current == target {
		return nil
	}
	parent := filepath.Dir(link)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	// Staged beside the link: it can live on a different filesystem from
	// Bunny's root. A fixed name, so a crash leaves one hidden link the next
	// sync replaces rather than litter nothing ever removes.
	tmp := filepath.Join(parent, "."+filepath.Base(link)+".bunny-tmp")
	if info, err := os.Lstat(tmp); err == nil && info.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("%s is in the way of staging the link", tmp)
	}
	return pointLink(link, target, tmp)
}

// insideRoot reports whether path, or the directory it resolves into, lies in
// root: a link reached through a symlinked directory is still inside.
func insideRoot(root, path string) bool {
	within := func(root, path string) bool {
		return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
	}
	if within(root, path) {
		return true
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot = root
	}
	// Resolve the parents, never the link itself, which points into the root
	// by design; the nearest existing ancestor decides.
	dir, rest := filepath.Dir(path), filepath.Base(path)
	for {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return within(realRoot, filepath.Join(real, rest))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}
