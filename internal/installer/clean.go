// Cache and staging cleanup: removes stale downloads and abandoned installs.
//
// "Stale" by default means:
//   - download cache files for uninstalled packages (orphan dirs)
//   - older versions of cache files for installed packages (keep current only)
//   - everything under the staging dir (crashed-install leftovers, always safe to drop)
//
// Per-package data dirs are NOT touched here: they hold whatever config
// redirected there, and are removed only by `bunny uninstall --purge`.
package installer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/charmbracelet/log"

	"github.com/cristatus/bunny/internal/catalog"
	"github.com/cristatus/bunny/internal/manifest"
	"github.com/cristatus/bunny/internal/paths"
	"github.com/cristatus/bunny/internal/state"
)

// Report summarizes what one Clean call did.
type Report struct {
	Removed []string // absolute paths that were deleted
	Bytes   int64    // total bytes freed
	Errors  []error  // paths that could not be inspected or removed
}

// Cleaner is the entry point. Construct via NewCleaner, call Clean.
type Cleaner struct {
	Paths     *paths.Paths
	Catalog   catalog.Loader
	Installed catalog.Loader
	State     *state.State
}

// NewCleaner constructs a Cleaner.
func NewCleaner(p *paths.Paths, cat catalog.Loader, st *state.State) *Cleaner {
	return &Cleaner{Paths: p, Catalog: cat, Installed: catalog.NewInstalled(cat, p.ManifestFile), State: st}
}

// Clean runs the cleanup pass.
//
//	id == "":  scan everything under the cache, staging and store roots.
//	id != "":  scope to one app (cache, staging and store for that id only).
//	all:       drop all download cache, including for installed apps.
func (c *Cleaner) Clean(id string, all bool) (*Report, error) {
	r := &Report{}

	if id != "" {
		if err := manifest.ValidateID(id); err != nil {
			return nil, fmt.Errorf("invalid package id %q: %w", id, err)
		}
		c.cleanOneCache(r, id, c.Paths.AppDownloadCache(id), all)
		if legacy := legacyDownloadCache(c.Paths, id); legacy != "" {
			c.cleanOneCache(r, id, legacy, all)
		}
		if c.recoverStagedUninstall(r, id) {
			c.cleanOneStaging(r, id)
		}
		c.cleanStore(r, id)
		return r, errors.Join(r.Errors...)
	}

	c.cleanAllStaging(r)
	c.cleanStore(r, "")
	c.cleanAllCache(r, all)
	return r, errors.Join(r.Errors...)
}

// --- per-app ---

func (c *Cleaner) cleanOneCache(r *Report, id, dir string, all bool) {
	if _, err := os.Stat(dir); err != nil {
		if !os.IsNotExist(err) {
			r.Errors = append(r.Errors, fmt.Errorf("inspect cache directory %s: %w", dir, err))
		}
		return
	}
	c.cleanPackageCache(r, id, dir, all)
}

// legacyDownloadCache is the old location for package downloads, except
// where the name was also used by remote catalogs.
func legacyDownloadCache(p *paths.Paths, id string) string {
	dir := filepath.Join(p.Cache(), id)
	if dir == p.CatalogCacheRoot() {
		return ""
	}
	return dir
}

// recoverStagedUninstall puts back the package link an interrupted uninstall
// moved into staging. Without this, clearing staging would delete the only
// link while state still records the package as installed. It reports whether
// staging is safe to clear: a failed restoration keeps it for a later retry.
func (c *Cleaner) recoverStagedUninstall(r *Report, id string) bool {
	if c.State == nil || !c.State.IsInstalled(id) {
		return true
	}
	finalDir := c.Paths.AppDir(id)
	if _, err := os.Lstat(finalDir); err == nil {
		return true
	} else if !os.IsNotExist(err) {
		r.Errors = append(r.Errors, fmt.Errorf("inspect package link %s: %w", finalDir, err))
		return false
	}
	trash := filepath.Join(c.Paths.StagingDir(id), "removed")
	target, err := os.Readlink(trash)
	if err != nil {
		return true
	}
	want, err := versionLinkTarget(finalDir, c.Paths.VersionDir(id, c.State.Packages[id].Version))
	if err != nil || target != want {
		return true
	}
	if err := os.MkdirAll(filepath.Dir(finalDir), 0755); err != nil {
		r.Errors = append(r.Errors, fmt.Errorf("restore package link %s: %w", finalDir, err))
		return false
	}
	if err := os.Rename(trash, finalDir); err != nil {
		r.Errors = append(r.Errors, fmt.Errorf("restore package link %s: %w", finalDir, err))
		return false
	}
	return true
}

// cleanOneStaging drops a package's abandoned staging dir.
func (c *Cleaner) cleanOneStaging(r *Report, id string) {
	dir := c.Paths.StagingDir(id)
	if _, err := os.Stat(dir); err == nil {
		c.removeAll(r, dir)
	} else if !os.IsNotExist(err) {
		r.Errors = append(r.Errors, fmt.Errorf("inspect staging directory %s: %w", dir, err))
	}
}

// cleanStore drops every tree in the store no package link points at: the
// versions updates left behind for processes that might still run them, and
// the trees of packages no longer installed. only, when set, limits it to one
// package.
func (c *Cleaner) cleanStore(r *Report, only string) {
	stale, err := StaleVersions(c.Paths, c.State)
	if err != nil {
		r.Errors = append(r.Errors, fmt.Errorf("read store: %w", err))
		return
	}
	for _, path := range stale {
		pkg := filepath.Dir(path)
		if only != "" && filepath.Base(pkg) != only {
			continue
		}
		c.remove(r, path, removeOwnedTree) // keeps the marker until the rest is gone
		_ = os.Remove(pkg)                 // the package's store dir, once nothing is left in it
	}
}

// --- all-apps ---

func (c *Cleaner) cleanAllCache(r *Report, all bool) {
	downloads := c.Paths.DownloadCacheRoot()
	entries, err := os.ReadDir(downloads)
	if err != nil && !os.IsNotExist(err) {
		r.Errors = append(r.Errors, fmt.Errorf("read download cache directory: %w", err))
	}
	for _, e := range entries {
		if e.IsDir() {
			c.cleanPackageCache(r, e.Name(), filepath.Join(downloads, e.Name()), all)
		}
	}

	cacheRoot := c.Paths.Cache()
	entries, err = os.ReadDir(cacheRoot)
	if err != nil {
		if !os.IsNotExist(err) {
			r.Errors = append(r.Errors, fmt.Errorf("read cache directory: %w", err))
		}
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue // top-level files — handled below
		}
		id := e.Name()
		dir := filepath.Join(cacheRoot, id)
		if dir == downloads {
			continue
		}
		if dir == c.Paths.CatalogCacheRoot() {
			// Catalog indexes, not package downloads: nothing here is named
			// after a package, so the is-it-installed test below would delete
			// the lot. Dropping them costs a re-fetch, so only --all does.
			if all {
				c.removeAll(r, dir)
			}
			continue
		}
		// Older layouts put package downloads directly under the cache root.
		c.cleanPackageCache(r, id, dir, all)
	}

	if all {
		// Top-level files, so a catalog re-fetches on the next operation.
		for _, e := range entries {
			if e.IsDir() || isDisposableMarker(e.Name()) {
				continue // keep CACHEDIR.TAG/.nobackup so the dir stays tagged
			}
			c.removeFile(r, filepath.Join(cacheRoot, e.Name()))
		}
	}
}

func (c *Cleaner) cleanPackageCache(r *Report, id, dir string, all bool) {
	if all || !c.State.IsInstalled(id) {
		c.removeAll(r, dir)
		return
	}
	c.pruneCacheDir(r, id, dir)
}

func (c *Cleaner) cleanAllStaging(r *Report) {
	staging := c.Paths.Staging()
	entries, err := os.ReadDir(staging)
	if err != nil {
		if !os.IsNotExist(err) {
			r.Errors = append(r.Errors, fmt.Errorf("read staging directory %s: %w", staging, err))
		}
		return
	}
	for _, e := range entries {
		if isDisposableMarker(e.Name()) {
			continue // keep the dir tagged disposable even when empty
		}
		if e.IsDir() && !c.recoverStagedUninstall(r, e.Name()) {
			continue // keep staging until its package link is restored
		}
		c.removeAll(r, filepath.Join(staging, e.Name()))
	}
}

// pruneCacheDir keeps only the cache files referenced by the current manifest,
// drops the rest. Used for installed apps when --all is not set.
func (c *Cleaner) pruneCacheDir(r *Report, id, dir string) {
	keep, err := c.expectedFiles(id)
	if err != nil {
		r.Errors = append(r.Errors, err)
		return
	}
	if len(keep) == 0 {
		// Manifest unloadable — leave the dir alone rather than wipe it.
		return
	}
	keepSet := map[string]bool{}
	for _, k := range keep {
		keepSet[k] = true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		r.Errors = append(r.Errors, fmt.Errorf("read cache directory %s: %w", dir, err))
		return
	}
	for _, e := range entries {
		if keepSet[e.Name()] {
			continue
		}
		c.removeFile(r, filepath.Join(dir, e.Name()))
	}
}

// expectedFiles returns the basenames of cache files that the current
// manifest's `sources:` would write to the package's download cache.
func (c *Cleaner) expectedFiles(id string) ([]string, error) {
	m, err := c.Installed.Load(id)
	if err != nil {
		return nil, fmt.Errorf("load installed manifest %s while pruning cache: %w", id, err)
	}
	return cacheFileNames(c.Paths, m)
}

// cacheFileNames lists the basenames m's sources occupy in its download cache.
func cacheFileNames(p *paths.Paths, m *manifest.Manifest) ([]string, error) {
	vars := p.Vars(m.ID, m.Version)
	var names []string
	for _, s := range m.Sources {
		expanded := Source{
			Name:   manifest.Expand(s.Name, vars),
			URL:    manifest.Expand(s.URL, vars),
			File:   manifest.Expand(s.File, vars),
			SHA256: s.SHA256,
			SHA512: s.SHA512,
			Size:   s.Size,
		}
		name, err := safeFileName(expanded)
		if err != nil {
			return nil, fmt.Errorf("source filename for %s: %w", m.ID, err)
		}
		names = append(names, name)
	}
	return names, nil
}

// pruneDownloads drops every cached download of m's package except the files
// m itself would fetch. Best effort: a failure leaves files for `bunny clean`.
func pruneDownloads(p *paths.Paths, m *manifest.Manifest) {
	keep, err := cacheFileNames(p, m)
	if err != nil || len(keep) == 0 {
		return
	}
	dir := p.AppDownloadCache(m.ID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !slices.Contains(keep, e.Name()) {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				log.Warn("Failed to prune old download", "package", m.ID, "file", e.Name(), "error", err)
			}
		}
	}
}

// --- removal helpers ---

func (c *Cleaner) removeAll(r *Report, path string) { c.remove(r, path, os.RemoveAll) }

func (c *Cleaner) remove(r *Report, path string, removeFn func(string) error) {
	bytes := dirSize(path)
	if err := removeFn(path); err != nil {
		log.Warn("Failed to remove", "path", path, "error", err)
		r.Errors = append(r.Errors, fmt.Errorf("remove %s: %w", path, err))
		return
	}
	r.Removed = append(r.Removed, path)
	r.Bytes += bytes
	log.Info("Removed", "path", path, "size", FormatBytes(bytes))
}

func (c *Cleaner) removeFile(r *Report, path string) {
	info, err := os.Stat(path)
	if err != nil {
		if !os.IsNotExist(err) {
			r.Errors = append(r.Errors, fmt.Errorf("inspect %s: %w", path, err))
		}
		return
	}
	bytes := info.Size()
	if info.IsDir() {
		bytes = dirSize(path)
	}
	if err := os.RemoveAll(path); err != nil {
		log.Warn("Failed to remove", "path", path, "error", err)
		r.Errors = append(r.Errors, fmt.Errorf("remove %s: %w", path, err))
		return
	}
	r.Removed = append(r.Removed, path)
	r.Bytes += bytes
	log.Info("Removed", "path", path, "size", FormatBytes(bytes))
}

// dirSize sums file sizes recursively. Returns 0 on error.
func dirSize(path string) int64 {
	var total int64
	_ = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// FormatBytes renders a byte count in the largest sensible unit.
func FormatBytes(b int64) string {
	const k = 1024
	if b < k {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(k), 0
	for n := b / k; n >= k; n /= k {
		div *= k
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
