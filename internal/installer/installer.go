// Package installer orchestrates the install/uninstall workflow: download
// sources, run prepare in the install-time sandbox, place files, register
// shims and desktop integration, persist state.
package installer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/charmbracelet/log"
	"gopkg.in/yaml.v3"

	"github.com/cristatus/bunny/internal/catalog"
	"github.com/cristatus/bunny/internal/desktop"
	"github.com/cristatus/bunny/internal/fsutil"
	"github.com/cristatus/bunny/internal/manifest"
	"github.com/cristatus/bunny/internal/paths"
	"github.com/cristatus/bunny/internal/runtime"
	"github.com/cristatus/bunny/internal/shim"
	"github.com/cristatus/bunny/internal/state"
)

// PrepareFn runs an install-time bwrap step over the staging root. Defaults to
// runtime.PrepareStepsContext; tests inject a noop.
type PrepareFn func(ctx context.Context, workDir, srcDir string, shadow map[string]string, commands []string, vars map[string]string) error

// BunnyPathFn returns the absolute path to the bunny binary that shims should
// point at. Defaults to shim.BunnyBinaryPath; tests inject a fixed value.
type BunnyPathFn func(binDir string) (string, error)

// SaveStateFn persists state. Tests inject failures so install/uninstall do
// not accidentally degrade state persistence errors into warnings.
type SaveStateFn func(st *state.State, path string) error

type ValidateBinaryFn func(m *manifest.Manifest, vars map[string]string, seedDir string) error

// Installer holds the long-lived dependencies the install workflow needs.
type Installer struct {
	Paths     *paths.Paths
	Catalog   catalog.Loader
	Installed catalog.Loader
	State     *state.State
	Download  *Downloader

	// Links maps a package id to a path kept as a link to its install
	// directory, from config.
	Links map[string]string

	Prepare          PrepareFn
	BunnyPath        BunnyPathFn
	SaveState        SaveStateFn
	ValidateBinaries ValidateBinaryFn

	// Version is stamped into each install tree's marker, as provenance for
	// working out later which bunny put a directory there.
	Version string
}

// New returns an Installer wired with default Download + Prepare + BunnyPath.
func New(paths *paths.Paths, cat catalog.Loader, st *state.State) *Installer {
	return &Installer{
		Paths:            paths,
		Catalog:          cat,
		Installed:        catalog.NewInstalled(cat, paths.ManifestFile),
		State:            st,
		Download:         NewDownloader(),
		Prepare:          runtime.PrepareStepsContext,
		ValidateBinaries: validateBinaries,
		BunnyPath:        shim.BunnyBinaryPath,
		SaveState: func(st *state.State, path string) error {
			return st.Save(path)
		},
	}
}

// Install runs the full workflow for a single package ID. force=true
// re-installs even if the same version is already present.
func (i *Installer) Install(ctx context.Context, id string, force bool, hook ProgressHook) error {
	if err := RecoverPendingInstall(i.Paths, i.Links); err != nil {
		return fmt.Errorf("recover interrupted install: %w", err)
	}
	if hook == nil {
		hook = noopHook{}
	}
	// One handle, so the manifest, its files and the recorded source share a
	// catalog.
	pkg, err := catalog.ResolvePackage(i.Catalog, id)
	if err != nil {
		return fmt.Errorf("resolve package: %w", err)
	}
	m, err := pkg.LoadManifest()
	if err != nil {
		return fmt.Errorf("load manifest: %w", err)
	}
	stateBefore := i.State.Clone()
	var oldManifest *manifest.Manifest
	if i.State.IsInstalled(id) {
		oldManifest, err = i.loadInstalledManifest(id)
		if err != nil {
			return fmt.Errorf("load previous installed manifest: %w", err)
		}
	}
	cacheBefore, err := snapshotFile(i.Paths.ManifestFile(id))
	if err != nil {
		return fmt.Errorf("snapshot installed manifest: %w", err)
	}
	oldCommands := i.State.CommandsOwnedBy(id)
	newCommands := binNames(m)
	becomeActive := i.State.ActivatesOnInstall(id, m.Provides)
	changedCommands := newCommands
	if !becomeActive {
		changedCommands = nil
	}
	replacedCommands := append([]string(nil), oldCommands...)
	if m.Provides != "" && becomeActive {
		replacedCommands = appendMissing(replacedCommands, i.State.CommandsForCapability(m.Provides)...)
	}

	if !force && i.alreadyInstalledSame(id, m.Version) {
		return fmt.Errorf("%s@%s is already installed (use --force to reinstall)", id, m.Version)
	}

	log.Info("Installing", "package", m.Name, "version", m.Version)

	if err := i.checkRequires(m); err != nil {
		return err
	}
	if err := i.State.CheckCommandConflicts(id, m.Provides, newCommands); err != nil {
		return err
	}
	if err := i.checkIntegrationConflicts(id, m); err != nil {
		return err
	}

	kind := m.KindOf()
	if i.State.IsInstalled(id) {
		// An update keeps the existing install path even if the catalog kind changes.
		kind = i.State.KindOf(id)
		if !manifest.KnownKind(kind) {
			kind = manifest.KindCLI
		}
	}
	destDir := i.Paths.InstallDir(id, kind)
	// The build has its own directory under the package's staging dir, which
	// also holds what a reinstall sets aside: clearing the build must never
	// reach the only copy of the tree being replaced.
	workDir := filepath.Join(i.Paths.StagingDir(id), "build")
	srcDir := filepath.Join(workDir, "src")
	pkgDir := filepath.Join(workDir, "pkg")
	// seedDir stands in for {data} inside the sandbox: prepare writes to the
	// real data path, the bytes land here, and seedData merges them out once
	// the install commits.
	seedDir := filepath.Join(workDir, "seed")
	dataDir := i.Paths.AppData(id)
	committed := false
	var createdShadow []string
	// Removing the package's staging dir succeeds only once it is empty, so
	// a tree a reinstall set aside there is never swept with the build. A
	// failed install also returns any {data} directory prepare created on its
	// behalf to the state it found.
	cleanup := func() {
		os.RemoveAll(workDir)
		os.Remove(filepath.Dir(workDir))
		if !committed {
			for i := len(createdShadow) - 1; i >= 0; i-- {
				_ = os.Remove(createdShadow[i])
			}
		}
	}

	log.Debug("Install layout", "package", id, "kind", kind,
		"target", destDir, "staging", workDir,
		"downloads", i.Paths.AppDownloadCache(id), "data", i.Paths.AppData(id),
		"manifest", i.Paths.ManifestFile(id))

	cleanup() // remove any stale work dir
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		return err
	}
	if err := os.MkdirAll(pkgDir, 0755); err != nil {
		cleanup()
		return err
	}
	if err := os.MkdirAll(seedDir, 0755); err != nil {
		cleanup()
		return err
	}

	// Tag the download cache and the staging root as disposable so backup
	// tools skip them.
	markDisposable(i.Paths.Cache())
	markDisposable(i.Paths.Staging())

	// {data} expands to the path the package will really see at run time, so a
	// manifest can bake it into a config file and seed that same directory in
	// one step, with one placeholder. The sandbox stands seedDir in its place
	// to make it writable.
	shadow := map[string]string{dataDir: seedDir}
	prepareVars := map[string]string{
		"id":      id,
		"version": m.Version,
		"src":     srcDir,
		"pkg":     pkgDir,
		"work":    workDir,
		"data":    dataDir,
	}

	hook.Phase("downloading")
	if err := i.fetchSources(ctx, m, srcDir, prepareVars, hook); err != nil {
		cleanup()
		return err
	}

	for real := range shadow {
		if _, err := os.Lstat(real); os.IsNotExist(err) {
			createdShadow = append(createdShadow, real)
		}
	}
	hook.Phase("extracting")
	if err := i.runPrepare(ctx, m, workDir, srcDir, shadow, prepareVars); err != nil {
		cleanup()
		return err
	}
	info, err := os.Lstat(pkgDir)
	if err != nil {
		cleanup()
		return fmt.Errorf("inspect prepared package directory %s: %w", pkgDir, err)
	}
	if !info.IsDir() {
		cleanup()
		return fmt.Errorf("prepared package directory %s must be a directory", pkgDir)
	}
	if err := i.ValidateBinaries(m, i.Paths.VarsAt(id, m.Version, pkgDir), seedDir); err != nil {
		cleanup()
		return err
	}

	if err := writePackageMarker(pkgDir, packageMarker{
		ID: id, Version: m.Version, Kind: kind, Bunny: i.Version,
	}); err != nil {
		cleanup()
		return fmt.Errorf("mark install tree: %w", err)
	}
	if err := i.preflightPlacement(id, m.Version, destDir, force); err != nil {
		cleanup()
		return err
	}
	journal, err := startInstallTransaction(i, id, destDir, workDir, m.Version,
		appendMissing(slices.Clone(replacedCommands), changedCommands...))
	if err != nil {
		cleanup()
		return fmt.Errorf("record install transaction: %w", err)
	}
	// abort ends a failed install once the in-process rollback has run: recovery
	// replays the journal, which is idempotent, and clears it. Left behind, the
	// journal would be judged against whatever state a later command saves.
	abort := func() {
		if err := RecoverPendingInstall(i.Paths, i.Links); err != nil {
			log.Warn("Failed to clear the install transaction; the next bunny command retries it", "package", id, "error", err)
		}
		cleanup()
	}

	hook.Phase("installing")
	placed, err := i.place(id, m.Version, destDir, pkgDir)
	if err != nil {
		abort()
		return err
	}
	if err := journal.captureIntegration(i, oldManifest, m); err != nil {
		_ = placed.Rollback()
		abort()
		return fmt.Errorf("record integration transaction: %w", err)
	}

	// Shims are how the user actually launches the app — failure here is a
	// hard install failure, not a soft-warn. Without a shim, state would
	// claim the package is installed but `bunny run <id>` and direct shim
	// invocation would silently break.
	if becomeActive {
		if err := i.installShims(m); err != nil {
			*i.State = *stateBefore
			i.rollbackInstall(placed, replacedCommands, changedCommands)
			abort()
			return fmt.Errorf("install shims: %w", err)
		}
		log.Debug("Installed shims", "package", id, "dir", i.Paths.Bin(), "commands", newCommands)
	}

	integrationFiles, err := i.replaceDesktopIntegration(oldManifest, m, id, placed.finalDir)
	if err != nil {
		*i.State = *stateBefore
		i.rollbackInstall(placed, replacedCommands, changedCommands)
		i.restoreOldDesktopIntegration(oldManifest, id, placed.finalDir)
		abort()
		return fmt.Errorf("install desktop integration: %w", err)
	}

	// The cached manifest is part of the runtime contract, not optional cache:
	// stage it before state so an installed package is always runnable offline.
	if err := writeManifestCache(i.Paths.ManifestFile(id), m); err != nil {
		*i.State = *stateBefore
		i.rollbackInstall(placed, replacedCommands, changedCommands)
		i.restoreDesktopIntegration(oldManifest, m, integrationFiles, id, placed.finalDir)
		abort()
		return fmt.Errorf("cache installed manifest: %w", err)
	}
	if err := i.removeShims(shim.Difference(replacedCommands, newCommands)); err != nil {
		*i.State = *stateBefore
		if restoreErr := cacheBefore.Restore(i.Paths.ManifestFile(id)); restoreErr != nil {
			log.Warn("Failed to restore installed manifest", "package", id, "error", restoreErr)
		}
		i.rollbackInstall(placed, replacedCommands, changedCommands)
		i.restoreDesktopIntegration(oldManifest, m, integrationFiles, id, placed.finalDir)
		abort()
		return fmt.Errorf("remove stale shims: %w", err)
	}

	i.State.SetInstalled(id, m.Version, m.Provides, kind)
	i.State.SetSource(id, pkg.Source.Name)
	i.State.SetFiles(id, i.storedIntegrationFiles(integrationFiles))
	switch {
	case m.Provides != "" && becomeActive:
		if err := i.State.SetProviderCommands(m.Provides, id, newCommands); err != nil {
			*i.State = *stateBefore
			if restoreErr := cacheBefore.Restore(i.Paths.ManifestFile(id)); restoreErr != nil {
				log.Warn("Failed to restore installed manifest", "package", id, "error", restoreErr)
			}
			i.rollbackInstall(placed, replacedCommands, changedCommands)
			i.restoreDesktopIntegration(oldManifest, m, integrationFiles, id, placed.finalDir)
			abort()
			return fmt.Errorf("activate provider commands: %w", err)
		}
	case m.Provides == "":
		i.State.SetCommands(id, newCommands)
	}
	// m.Provides != "" && !becomeActive: installed as an inactive provider —
	// no shims, no owned commands, active provider untouched.
	if err := i.saveState(); err != nil {
		*i.State = *stateBefore
		if err := cacheBefore.Restore(i.Paths.ManifestFile(id)); err != nil {
			log.Warn("Failed to restore installed manifest", "package", id, "error", err)
		}
		i.rollbackInstall(placed, replacedCommands, changedCommands)
		i.restoreDesktopIntegration(oldManifest, m, integrationFiles, id, placed.finalDir)
		abort()
		return fmt.Errorf("save state: %w", err)
	}
	committed = true
	commitErr := placed.Commit()
	if commitErr != nil {
		log.Warn("Failed to remove replaced versions", "package", id, "error", commitErr)
	}
	pruneDownloads(i.Paths, m)
	if err := SyncCurrent(i.Paths, i.State); err != nil {
		log.Warn("Failed to update current links", "error", err)
	}
	if err := SyncLinks(i.Paths, i.State, i.Links); err != nil {
		log.Warn("Failed to update configured links", "error", err)
	}

	// Merge what prepare wrote through the {data} shadow, once nothing can roll
	// back: an install that failed earlier leaves the user's data dir as it
	// was. A failure here costs a default config, not an install state already
	// records, so it warns rather than unwinding a committed install.
	if err := seedData(seedDir, dataDir); err != nil {
		log.Warn("Failed to seed package data", "package", id, "dir", dataDir, "error", err)
	}

	cleanup()
	if commitErr == nil {
		if err := os.Remove(i.Paths.TransactionFile()); err != nil {
			log.Warn("Failed to clear committed install transaction", "package", id, "error", err)
		}
	}
	log.Info("Installed", "package", m.Name, "version", m.Version)
	log.Debug("Install complete", "package", id, "path", placed.finalDir,
		"manifest", i.Paths.ManifestFile(id))
	return nil
}

func validateBinaries(m *manifest.Manifest, vars map[string]string, seedDir string) error {
	for _, bin := range m.Bin {
		path := manifest.Expand(bin.Path, vars)
		candidates := []string{path}
		if data := vars["data"]; data != "" {
			if rel, err := filepath.Rel(data, path); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
				candidates = append(candidates, filepath.Join(seedDir, rel))
			}
		}
		var info os.FileInfo
		var err error
		for _, candidate := range candidates {
			info, err = os.Stat(candidate)
			if err == nil {
				break
			}
		}
		if err != nil {
			return fmt.Errorf("binary %q at %s: %w", bin.Name, path, err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return fmt.Errorf("binary %q at %s is not an executable file", bin.Name, path)
		}
	}
	return nil
}

type fileSnapshot struct {
	data   []byte
	mode   os.FileMode
	exists bool
}

func snapshotFile(path string) (fileSnapshot, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return fileSnapshot{}, nil
	}
	if err != nil {
		return fileSnapshot{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return fileSnapshot{}, err
	}
	return fileSnapshot{data: data, mode: info.Mode().Perm(), exists: true}, nil
}

func (s fileSnapshot) Restore(path string) error {
	if !s.exists {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return fsutil.WriteFile(path, s.data, s.mode)
}

func writeManifestCache(path string, m *manifest.Manifest) error {
	data, err := yaml.Marshal(m)
	if err != nil {
		return err
	}
	return fsutil.WriteFile(path, data, 0644)
}

// loadInstalledManifest returns the manifest exactly as it was at install
// time by reading the per-app cache, falling back to the live catalog only
// when the cache is missing. Mirrors Manager.loadInstalledManifest so that
// uninstall sees the same view as the runtime paths.
func (i *Installer) loadInstalledManifest(id string) (*manifest.Manifest, error) {
	return i.Installed.Load(id)
}

// Uninstall removes a package. purge=true also removes the per-app data dir.
func (i *Installer) Uninstall(id string, purge bool) error {
	if err := RecoverPendingInstall(i.Paths, i.Links); err != nil {
		return fmt.Errorf("recover interrupted install: %w", err)
	}
	if !i.State.IsInstalled(id) {
		return fmt.Errorf("package %q is not installed", id)
	}
	if err := i.checkReverseDependencies(id); err != nil {
		return err
	}
	log.Info("Uninstalling", "package", id)
	log.Debug("Uninstall layout", "package", id, "path", i.Paths.AppDir(id),
		"manifest", i.Paths.ManifestFile(id), "data", i.Paths.AppData(id), "purge", purge)
	stateBefore := i.State.Clone()

	// Best-effort manifest load: prefer the install-time cache so we clean up
	// exactly what was installed (icons, .desktop entries, completions) even
	// if the catalog manifest has since changed shape or vanished. Fall back
	// to the catalog only if the cache is missing — and if both are gone,
	// proceed with whatever state has.
	installedManifest, manifestErr := i.loadInstalledManifest(id)
	if manifestErr != nil && !catalog.Unresolved(manifestErr) {
		return fmt.Errorf("load installed manifest: %w", manifestErr)
	}
	m := installedManifest
	names := i.State.CommandsOwnedBy(id)
	if m != nil {
		for _, name := range binNames(m) {
			if owner, ok := i.State.CommandOwner(name); !ok || owner == id {
				names = appendMissing(names, name)
			}
		}
	}

	// Work out the fallback provider before recording the transaction, so the
	// journal knows every shim uninstall may remove or add.
	capability := i.State.Packages[id].Provides
	wasActive := capability != "" && i.State.Providers[capability] == id
	var fallbackID string
	var fallbackManifest *manifest.Manifest
	var fallbackNames []string
	if wasActive {
		future := i.State.Clone()
		future.SetUninstalled(id)
		fallbackID = future.ResolveProvider(capability)
		if fallbackID != "" {
			var err error
			fallbackManifest, err = i.loadInstalledManifest(fallbackID)
			if err != nil {
				return fmt.Errorf("load fallback provider %s: %w", fallbackID, err)
			}
			fallbackNames = binNames(fallbackManifest)
		}
	}

	if _, err := startUninstallTransaction(i, id, m,
		appendMissing(slices.Clone(names), fallbackNames...), purge); err != nil {
		return fmt.Errorf("record uninstall transaction: %w", err)
	}
	abort := func() {
		if err := RecoverPendingInstall(i.Paths, i.Links); err != nil {
			log.Warn("Failed to clear the uninstall transaction; the next bunny command retries it", "package", id, "error", err)
		}
	}

	removed, err := i.stageRemoveApp(id)
	if err != nil {
		abort()
		return err
	}
	log.Debug("Removing shims", "package", id, "dir", i.Paths.Bin(), "commands", names)
	ours := i.presentShims(names)
	if err := i.removeShims(names); err != nil {
		// Remove carries on past a name it refuses, so the ones before and
		// after it are gone. Put back exactly those: restoring every name
		// would be refused as a batch over the one that failed.
		_ = removed.Rollback()
		i.restoreShims(ours)
		abort()
		return fmt.Errorf("remove shims: %w", err)
	}
	if err := i.removeDesktopIntegration(m, i.ownedFiles(id, m)); err != nil {
		i.rollbackUninstall(removed, m, id, names, nil)
		abort()
		return fmt.Errorf("remove desktop integration: %w", err)
	}

	// The capability comes from state, not the removed package's manifest:
	// state always knows what the package provided even when its cached manifest
	// is missing/corrupt. SetUninstalled records a fallback provider from state
	// too, so gating the shim/command wiring on the manifest would leave the
	// fallback recorded but unwired (no commands, no shim).
	i.State.SetUninstalled(id)
	if wasActive && fallbackID != "" {
		if err := i.State.CheckCommandConflicts(fallbackID, capability, fallbackNames); err != nil {
			*i.State = *stateBefore
			i.rollbackUninstall(removed, m, id, names, nil)
			abort()
			return fmt.Errorf("activate fallback provider %s: %w", fallbackID, err)
		}
		if err := i.installShims(fallbackManifest); err != nil {
			*i.State = *stateBefore
			i.rollbackUninstall(removed, m, id, names, fallbackNames)
			abort()
			return fmt.Errorf("restore fallback provider %s shims: %w", fallbackID, err)
		}
		if err := i.State.SetProviderCommands(capability, fallbackID, fallbackNames); err != nil {
			*i.State = *stateBefore
			i.rollbackUninstall(removed, m, id, names, fallbackNames)
			abort()
			return fmt.Errorf("activate fallback provider %s: %w", fallbackID, err)
		}
	}
	if err := i.saveState(); err != nil {
		*i.State = *stateBefore
		i.rollbackUninstall(removed, m, id, names, fallbackNames)
		abort()
		return fmt.Errorf("save state: %w", err)
	}
	var cleanupErrs []error
	if err := removed.Commit(); err != nil {
		cleanupErrs = append(cleanupErrs, fmt.Errorf("remove installed versions: %w", err))
	}
	if err := SyncCurrent(i.Paths, i.State); err != nil {
		cleanupErrs = append(cleanupErrs, fmt.Errorf("update current links: %w", err))
	}
	if err := SyncLinks(i.Paths, i.State, i.Links); err != nil {
		cleanupErrs = append(cleanupErrs, fmt.Errorf("update configured links: %w", err))
	}
	// Drop the manifest cache so a future Manager.loadInstalledManifest doesn't
	// keep returning a stale view of an uninstalled package. Best effort —
	// state.IsInstalled gates the runtime paths anyway.
	if err := os.Remove(i.Paths.ManifestFile(id)); err != nil && !os.IsNotExist(err) {
		cleanupErrs = append(cleanupErrs, fmt.Errorf("remove cached manifest: %w", err))
	}
	if err := os.RemoveAll(i.Paths.AppDownloadCache(id)); err != nil {
		cleanupErrs = append(cleanupErrs, fmt.Errorf("remove cached downloads: %w", err))
	}
	if legacy := legacyDownloadCache(i.Paths, id); legacy != "" {
		if err := os.RemoveAll(legacy); err != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("remove legacy cached downloads: %w", err))
		}
	}
	if purge {
		log.Debug("Purging package data", "package", id, "path", i.Paths.AppData(id))
		if err := os.RemoveAll(i.Paths.AppData(id)); err != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("remove app data: %w", err))
		}
	}
	if len(cleanupErrs) == 0 {
		if err := os.Remove(i.Paths.TransactionFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("clear uninstall transaction: %w", err))
		}
	}

	log.Info("Uninstalled", "package", id)
	if err := errors.Join(cleanupErrs...); err != nil {
		return fmt.Errorf("%s was uninstalled, but cleanup was incomplete: %w", id, err)
	}
	return nil
}

func (i *Installer) checkReverseDependencies(id string) error {
	future := i.State.Clone()
	future.SetUninstalled(id)
	var dependents []string
	for _, otherID := range i.State.Installed() {
		if otherID == id {
			continue
		}
		m, err := i.loadInstalledManifest(otherID)
		if err != nil {
			log.Warn("Skipping reverse-dependency check for an unreadable manifest", "package", otherID, "error", err)
			continue
		}
		for _, req := range m.Requires {
			capability, minMajor, hasMin := manifest.ParseRequirement(req)
			satisfied := future.IsSatisfied(req)
			if hasMin {
				satisfied = future.ResolveProviderMin(capability, minMajor) != ""
			}
			if !satisfied {
				dependents = append(dependents, fmt.Sprintf("%s requires %s", otherID, req))
				break
			}
		}
	}
	if len(dependents) > 0 {
		return fmt.Errorf("cannot uninstall %q: %s", id, strings.Join(dependents, "; "))
	}
	return nil
}

// --- internal steps ---

func (i *Installer) alreadyInstalledSame(id, version string) bool {
	if !i.State.IsInstalled(id) {
		return false
	}
	return i.State.Packages[id].Version == version
}

func (i *Installer) saveState() error {
	if i.SaveState != nil {
		return i.SaveState(i.State, i.Paths.StateFile())
	}
	return i.State.Save(i.Paths.StateFile())
}

func (i *Installer) checkRequires(m *manifest.Manifest) error {
	for _, req := range m.Requires {
		capability, minMajor, hasMin := manifest.ParseRequirement(req)
		if hasMin {
			if i.State.ResolveProviderMin(capability, minMajor) == "" {
				return fmt.Errorf("%s requires %q which is not installed", m.ID, req)
			}
		} else {
			if !i.State.IsSatisfied(req) {
				return fmt.Errorf("%s requires %q which is not installed", m.ID, req)
			}
		}
	}
	return nil
}

func (i *Installer) checkIntegrationConflicts(id string, m *manifest.Manifest) error {
	desired := integrationDestinations(m, i.Paths.Vars(id, m.Version))
	for _, otherID := range i.State.Installed() {
		if otherID == id {
			continue
		}
		other, err := i.loadInstalledManifest(otherID)
		if err != nil {
			return fmt.Errorf("load %s while checking integration ownership: %w", otherID, err)
		}
		for destination := range integrationDestinations(other, i.Paths.Vars(otherID, other.Version)) {
			if desired[destination] {
				return fmt.Errorf("integration path %q is already owned by %q", destination, otherID)
			}
		}
	}
	return nil
}

func integrationDestinations(m *manifest.Manifest, vars map[string]string) map[string]bool {
	out := map[string]bool{}
	for _, entry := range m.Desktop {
		out["desktop/"+entry.ID] = true
	}
	for _, icon := range m.Icons {
		size := icon.Size
		if size == "" {
			size = "128x128"
		}
		ext := filepath.Ext(manifest.Expand(icon.Src, vars))
		out["icon/"+size+"/"+icon.Name+ext] = true
	}
	if m.Completions != nil {
		for shell, source := range map[string]string{
			"bash": m.Completions.Bash,
			"zsh":  m.Completions.Zsh,
			"fish": m.Completions.Fish,
		} {
			if source != "" {
				out["completion/"+shell+"/"+filepath.Base(manifest.Expand(source, vars))] = true
			}
		}
	}
	for _, entry := range m.Man {
		expanded := manifest.Expand(entry, vars)
		if section := manifest.ManSection(expanded); section != "" {
			out["man/"+section+"/"+filepath.Base(expanded)] = true
			continue
		}
		// A directory entry's page names aren't known until install (they
		// come from whatever prepare: extracts), so this can only register
		// the directory itself: it catches two manifests declaring the exact
		// same directory, not two directories that happen to produce the
		// same filename.
		out["man-dir/"+expanded] = true
	}
	return out
}

func (i *Installer) fetchSources(ctx context.Context, m *manifest.Manifest, srcDir string, vars map[string]string, hook ProgressHook) error {
	dlSources := make([]Source, 0, len(m.Sources))
	for _, s := range m.Sources {
		dlSources = append(dlSources, Source{
			Name:   manifest.Expand(s.Name, vars),
			URL:    manifest.Expand(s.URL, vars),
			File:   manifest.Expand(s.File, vars),
			SHA256: s.SHA256,
			SHA512: s.SHA512,
			Size:   s.Size,
		})
	}
	cacheDir := i.Paths.AppDownloadCache(m.ID)
	if legacy := legacyDownloadCache(i.Paths, m.ID); legacy != "" {
		if info, err := os.Lstat(legacy); err == nil && info.IsDir() {
			if err := os.MkdirAll(filepath.Dir(cacheDir), 0755); err != nil {
				return fmt.Errorf("create download cache root: %w", err)
			}
			if _, err := os.Lstat(cacheDir); os.IsNotExist(err) {
				if err := os.Rename(legacy, cacheDir); err != nil {
					log.Warn("Failed to move legacy download cache", "package", m.ID, "error", err)
				}
			}
		}
	}
	paths, err := i.Download.FetchAllContext(ctx, cacheDir, dlSources, hook.Download)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	// Hard-link or copy each archive into srcDir so prepare can find it locally.
	for j, p := range paths {
		dst := filepath.Join(srcDir, filepath.Base(p))
		if dlSources[j].File != "" {
			dst = filepath.Join(srcDir, dlSources[j].File)
		}
		os.Remove(dst)
		if err := os.Link(p, dst); err != nil {
			// Fall back to copy if hard-link fails (e.g. cross-device).
			if cerr := copyFile(p, dst); cerr != nil {
				return fmt.Errorf("stage source %s: %w", filepath.Base(p), cerr)
			}
		}
	}
	return nil
}

func (i *Installer) runPrepare(ctx context.Context, m *manifest.Manifest, workDir, srcDir string, shadow map[string]string, vars map[string]string) error {
	if len(m.Prepare) == 0 {
		return nil
	}
	// A shadow mounts staging over the real path, and bwrap can only create
	// that mountpoint where something is already writable. Under $HOME the
	// sandbox's --tmpfs supplies it; under a BUNNY_HOME elsewhere the path
	// falls inside the read-only bind, and prepare fails before it starts.
	for real := range shadow {
		if err := os.MkdirAll(real, 0755); err != nil {
			return fmt.Errorf("create shadowed directory %s: %w", real, err)
		}
	}
	return i.Prepare(ctx, workDir, srcDir, shadow, m.Prepare, vars)
}

// placement tracks a version swap until state has been saved.
type placement struct {
	finalDir string // the package's path, a link into the store
	storeDir string // the tree this install placed
	// prevTarget is what the link held before, "" when there was none.
	prevTarget string
	// storeBackup is the same version's earlier tree, set aside by --force.
	storeBackup string
	tmpLink     string
}

// Commit drops a tree --force replaced. Other versions stay: a process
// started from one may still be running, and `bunny clean` removes them.
func (p *placement) Commit() error {
	if p.storeBackup == "" {
		return nil
	}
	return removeOwnedTree(p.storeBackup)
}

func (p *placement) Rollback() error {
	var linkErr error
	if p.prevTarget != "" {
		linkErr = pointLink(p.finalDir, p.prevTarget, p.tmpLink)
	} else if err := os.Remove(p.finalDir); err != nil && !os.IsNotExist(err) {
		linkErr = err
	}
	return errors.Join(linkErr, p.restoreStore())
}

func (p *placement) restoreStore() error {
	if err := removeOwnedTree(p.storeDir); err != nil {
		return err
	}
	if p.storeBackup != "" {
		return os.Rename(p.storeBackup, p.storeDir)
	}
	return nil
}

func (i *Installer) preflightPlacement(id, version, finalDir string, force bool) error {
	if _, err := os.Lstat(finalDir); err == nil {
		if !force {
			return fmt.Errorf("%s already exists (use --force to reinstall)", finalDir)
		}
		if err := i.checkLink(finalDir, id); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return i.checkOwned(i.Paths.VersionDir(id, version), id)
}

// place moves pkgDir into the store as version, then points finalDir at it,
// after preflightPlacement has accepted both. Reinstalling the same version
// sets its tree aside until the caller commits after state save. If the swap
// fails, the previous install is restored before returning.
func (i *Installer) place(id, version, finalDir, pkgDir string) (*placement, error) {
	stage := i.Paths.StagingDir(id)
	p := &placement{
		finalDir: finalDir,
		storeDir: i.Paths.VersionDir(id, version),
		tmpLink:  filepath.Join(stage, "build", "link"),
	}
	for _, dir := range []string{filepath.Dir(p.storeDir), filepath.Dir(finalDir)} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, err
		}
	}
	if target, err := os.Readlink(finalDir); err == nil {
		p.prevTarget = target
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("inspect install destination %s: %w", finalDir, err)
	}
	if _, err := os.Lstat(p.storeDir); err == nil {
		backup := filepath.Join(stage, "replaced")
		os.RemoveAll(backup)
		if err := os.Rename(p.storeDir, backup); err != nil {
			return nil, fmt.Errorf("backup existing install: %w", err)
		}
		p.storeBackup = backup
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if err := os.Rename(pkgDir, p.storeDir); err != nil {
		if rerr := p.restoreStore(); rerr != nil {
			log.Error("Failed to restore previous install", "error", rerr, "backup", p.storeBackup)
		}
		return nil, fmt.Errorf("place app dir: %w", err)
	}
	target, err := versionLinkTarget(finalDir, p.storeDir)
	if err == nil {
		err = pointLink(finalDir, target, p.tmpLink)
	}
	if err != nil {
		if rerr := p.Rollback(); rerr != nil {
			log.Error("Failed to restore previous install", "error", rerr)
		}
		return nil, fmt.Errorf("switch %s to the new version: %w", finalDir, err)
	}
	return p, nil
}

type removalPlacement struct {
	id       string
	store    string
	finalDir string
	trashDir string
	existed  bool
}

// Commit deletes the moved-aside link and every tree of the package. The
// trees go even when there was no link to move: one deleted by hand, or left
// in staging by an earlier uninstall, must not strand them in the store.
func (p *removalPlacement) Commit() error {
	if err := os.Remove(p.trashDir); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = os.Remove(filepath.Dir(p.trashDir)) // the package's staging dir, once empty
	return removeVersions(p.store, p.id)
}

func (p *removalPlacement) Rollback() error {
	if !p.existed {
		return nil
	}
	return os.Rename(p.trashDir, p.finalDir)
}

// stageRemoveApp moves the package's link into its staging dir, leaving its
// trees in place until the uninstall commits, so a rollback is one rename.
func (i *Installer) stageRemoveApp(id string) (*removalPlacement, error) {
	finalDir := i.Paths.AppDir(id)
	p := &removalPlacement{
		id:       id,
		store:    i.Paths.PackageStore(id),
		finalDir: finalDir,
		trashDir: filepath.Join(i.Paths.StagingDir(id), "removed"),
	}
	if _, err := os.Lstat(finalDir); os.IsNotExist(err) {
		return p, nil
	} else if err != nil {
		return nil, fmt.Errorf("stat app dir: %w", err)
	}
	if err := i.checkLink(finalDir, id); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p.trashDir), 0755); err != nil {
		return nil, err
	}
	// A link left by an uninstall that died mid-swap is cleared.
	if err := os.Remove(p.trashDir); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err := os.Rename(finalDir, p.trashDir); err != nil {
		return nil, fmt.Errorf("stage app removal: %w", err)
	}
	p.existed = true
	return p, nil
}

func (i *Installer) installShims(m *manifest.Manifest) error {
	bunnyPath, err := i.BunnyPath(i.Paths.Bin())
	if err != nil {
		return fmt.Errorf("locate bunny binary: %w", err)
	}
	return shim.Install(i.Paths.Bin(), binNames(m), bunnyPath)
}

// ownedFiles is what bunny may overwrite or remove for id in the shared
// icon, completion and man directories: the files its last install recorded
// writing. An install that predates the record has none, and there every path
// its manifest declares stands in for it.
func (i *Installer) ownedFiles(id string, m *manifest.Manifest) []string {
	if pkg, ok := i.State.Packages[id]; ok && pkg.Files != nil {
		files := make([]string, 0, len(pkg.Files))
		for _, rel := range pkg.Files {
			files = append(files, filepath.Join(i.Paths.Root, rel))
		}
		return files
	}
	if m == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(desktop.ManagedFiles(i.Paths, m, i.Paths.Vars(id, m.Version))))
}

// storedIntegrationFiles turns absolute integration paths into the
// root-relative paths state records.
func (i *Installer) storedIntegrationFiles(files []string) []string {
	out := make([]string, 0, len(files))
	for _, path := range files {
		rel, err := filepath.Rel(i.Paths.Root, path)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			log.Warn("Ignoring integration file outside bunny root", "path", path)
			continue
		}
		out = append(out, rel)
	}
	return out
}

// installDesktopIntegration writes the package's entries, icons, completions
// and man pages. owned are the files bunny may overwrite; any other file
// already in place is left alone. It returns the files it wrote, including on
// error, which are what the caller records or undoes.
func (i *Installer) installDesktopIntegration(m *manifest.Manifest, owned []string, id, appDir string) ([]string, error) {
	finalVars := i.Paths.VarsAt(id, m.Version, appDir)
	claim := make(map[string]bool, len(owned))
	for _, path := range owned {
		claim[path] = true
	}
	if err := desktop.InstallEntries(i.Paths, m.Desktop, finalVars, id); err != nil {
		return nil, err
	}
	var written []string
	for _, install := range []func() ([]string, error){
		func() ([]string, error) { return desktop.InstallIcons(i.Paths, m.Icons, finalVars, claim) },
		func() ([]string, error) { return desktop.InstallCompletions(i.Paths, m.Completions, finalVars, claim) },
		func() ([]string, error) { return desktop.InstallMan(i.Paths, m.Man, finalVars, claim) },
	} {
		files, err := install()
		written = append(written, files...)
		if err != nil {
			return written, err
		}
	}
	if len(m.Icons) > 0 {
		desktop.RefreshIconCache(i.Paths) // so new icons show without a re-login
	}
	if len(m.Desktop) > 0 {
		desktop.RefreshDesktopDatabase(i.Paths)
	}
	return written, nil
}

// removeDesktopIntegration removes m's entries and the given owned files.
func (i *Installer) removeDesktopIntegration(m *manifest.Manifest, files []string) error {
	var errs []error
	if m != nil {
		if err := desktop.RemoveEntries(i.Paths, m.Desktop, m.ID); err != nil {
			errs = append(errs, err)
		}
	}
	if _, err := desktop.RemoveFiles(files); err != nil {
		errs = append(errs, err)
	}
	if m != nil && len(m.Icons) > 0 {
		desktop.RefreshIconCache(i.Paths) // drop removed icons from the theme cache
	}
	if m != nil && len(m.Desktop) > 0 {
		desktop.RefreshDesktopDatabase(i.Paths)
	}
	return errors.Join(errs...)
}

// replaceDesktopIntegration swaps old's integration for next's. On failure
// neither is left installed; see restoreOldDesktopIntegration.
func (i *Installer) replaceDesktopIntegration(old, next *manifest.Manifest, id, appDir string) ([]string, error) {
	owned := i.ownedFiles(id, old)
	if err := i.removeDesktopIntegration(old, owned); err != nil {
		return nil, fmt.Errorf("remove previous integration: %w", err)
	}
	written, err := i.installDesktopIntegration(next, owned, id, appDir)
	if err != nil {
		errs := []error{fmt.Errorf("install new integration: %w", err)}
		if removeErr := i.removeDesktopIntegration(next, written); removeErr != nil {
			errs = append(errs, fmt.Errorf("clean partial integration: %w", removeErr))
		}
		return nil, errors.Join(errs...)
	}
	return written, nil
}

// restoreDesktopIntegration undoes a successful replace whose install is being
// rolled back: written are the files the replace returned.
func (i *Installer) restoreDesktopIntegration(old, next *manifest.Manifest, written []string, id, appDir string) {
	if err := i.removeDesktopIntegration(next, written); err != nil {
		log.Warn("Failed to remove new desktop integration during rollback", "package", id, "error", err)
	}
	i.restoreOldDesktopIntegration(old, id, appDir)
}

// restoreOldDesktopIntegration reinstalls old's integration. State must hold
// the previous install's record again, and the app tree must be rolled back
// first so old's asset paths point at the old version.
func (i *Installer) restoreOldDesktopIntegration(old *manifest.Manifest, id, appDir string) {
	if old != nil {
		if _, err := i.installDesktopIntegration(old, i.ownedFiles(id, old), id, appDir); err != nil {
			log.Warn("Failed to restore previous desktop integration", "package", id, "error", err)
		}
	}
}

// presentShims are the names among names that are bunny's own shims right now.
func (i *Installer) presentShims(names []string) []string {
	bunnyPath, err := i.BunnyPath(i.Paths.Bin())
	if err != nil {
		return nil
	}
	var out []string
	for _, name := range names {
		if _, err := os.Lstat(i.Paths.Shim(name)); err != nil {
			continue
		}
		if shim.CheckOwnership(i.Paths.Bin(), name, bunnyPath) == nil {
			out = append(out, name)
		}
	}
	return out
}

// restoreShims reinstalls those of names that have gone missing.
func (i *Installer) restoreShims(names []string) {
	var missing []string
	for _, name := range names {
		if _, err := os.Lstat(i.Paths.Shim(name)); os.IsNotExist(err) {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return
	}
	bunnyPath, err := i.BunnyPath(i.Paths.Bin())
	if err == nil {
		err = shim.Install(i.Paths.Bin(), missing, bunnyPath)
	}
	if err != nil {
		log.Warn("Failed to restore shims", "commands", missing, "error", err)
	}
}

// removeShims drops the named shims, resolving the bunny binary first so the
// shim layer can verify it only ever unlinks symlinks Bunny created.
func (i *Installer) removeShims(names []string) error {
	if len(names) == 0 {
		return nil
	}
	bunnyPath, err := i.BunnyPath(i.Paths.Bin())
	if err != nil {
		return fmt.Errorf("locate bunny binary: %w", err)
	}
	return shim.Remove(i.Paths.Bin(), names, bunnyPath)
}

func (i *Installer) rollbackInstall(p *placement, oldCommands, newCommands []string) {
	if err := p.Rollback(); err != nil {
		log.Warn("Failed to roll back app directory", "path", p.finalDir, "error", err)
	}
	if err := i.removeShims(shim.Difference(newCommands, oldCommands)); err != nil {
		log.Warn("Failed to remove new shims during rollback", "error", err)
	}
	if len(oldCommands) == 0 {
		return
	}
	bunnyPath, err := i.BunnyPath(i.Paths.Bin())
	if err != nil {
		log.Warn("Failed to locate bunny binary while restoring shims", "error", err)
		return
	}
	if err := shim.Install(i.Paths.Bin(), oldCommands, bunnyPath); err != nil {
		log.Warn("Failed to restore previous shims", "error", err)
	}
}

func (i *Installer) rollbackUninstall(p *removalPlacement, m *manifest.Manifest, id string, names, fallbackNames []string) {
	if err := p.Rollback(); err != nil {
		log.Warn("Failed to roll back app removal", "path", p.finalDir, "error", err)
	}
	if err := i.removeShims(shim.Difference(fallbackNames, names)); err != nil {
		log.Warn("Failed to remove fallback shims during rollback", "error", err)
	}
	if len(names) > 0 {
		bunnyPath, err := i.BunnyPath(i.Paths.Bin())
		if err != nil {
			log.Warn("Failed to locate bunny binary while restoring shims", "error", err)
		} else if err := shim.Install(i.Paths.Bin(), names, bunnyPath); err != nil {
			log.Warn("Failed to restore previous shims", "error", err)
		}
	}
	if m != nil {
		if _, err := i.installDesktopIntegration(m, i.ownedFiles(id, m), id, i.Paths.AppDir(id)); err != nil {
			log.Warn("Failed to restore desktop integration", "package", id, "error", err)
		}
	}
}

func binNames(m *manifest.Manifest) []string {
	names := make([]string, 0, len(m.Bin))
	for _, b := range m.Bin {
		names = append(names, b.Name)
	}
	return names
}

func appendMissing(names []string, additions ...string) []string {
	seen := map[string]bool{}
	for _, name := range names {
		seen[name] = true
	}
	for _, name := range additions {
		if seen[name] {
			continue
		}
		names = append(names, name)
		seen[name] = true
	}
	return names
}

// seedData copies the tree a prepare step wrote through the {data} shadow into
// the real data directory, creating only what is not already there. Files are
// never replaced and never removed: {data} belongs to the package and to
// whoever has been editing its config since, so an upgrade seeds what is
// missing and leaves the rest alone. All writes stay inside dataDir: the
// package owns that tree and may have planted symlinks in it, so every
// component is checked and opened through a root.
func seedData(seedDir, dataDir string) error {
	entries, err := os.ReadDir(seedDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil // the common case: most packages seed nothing
	}
	if info, err := os.Lstat(dataDir); os.IsNotExist(err) {
		if err := os.MkdirAll(dataDir, 0755); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("package data directory %s is not a directory", dataDir)
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return filepath.WalkDir(seedDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == seedDir {
			return err
		}
		rel, err := filepath.Rel(seedDir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return seedMkdirAll(root, dataDir, rel)
		}
		if _, err := root.Lstat(rel); err == nil {
			log.Debug("Keeping existing data file", "path", filepath.Join(dataDir, rel))
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil // symlinks and devices are not something to seed
		}
		if err := seedMkdirAll(root, dataDir, filepath.Dir(rel)); err != nil {
			return err
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
		if errors.Is(err, os.ErrExist) {
			log.Debug("Keeping existing data file", "path", filepath.Join(dataDir, rel))
			return nil
		}
		if err != nil {
			return err
		}
		if err := f.Chmod(info.Mode().Perm()); err != nil {
			f.Close()
			_ = root.Remove(rel)
			return err
		}
		if _, err := io.Copy(f, src); err != nil {
			f.Close()
			_ = root.Remove(rel)
			return err
		}
		if err := f.Sync(); err != nil {
			f.Close()
			_ = root.Remove(rel)
			return err
		}
		if err := f.Close(); err != nil {
			_ = root.Remove(rel)
			return err
		}
		log.Debug("Seeded data file", "path", filepath.Join(dataDir, rel))
		return nil
	})
}

// seedMkdirAll creates rel beneath root one component at a time, refusing a
// symlink or non-directory planted in the way.
func seedMkdirAll(root *os.Root, dataDir, rel string) error {
	if rel == "." || rel == "" {
		return nil
	}
	current := ""
	for _, part := range strings.Split(filepath.Clean(rel), string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := root.Lstat(current)
		switch {
		case err == nil:
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("seed path %s traverses a symlink", filepath.Join(dataDir, current))
			}
			if !info.IsDir() {
				return fmt.Errorf("seed path %s is not a directory", filepath.Join(dataDir, current))
			}
		case os.IsNotExist(err):
			if err := root.Mkdir(current, 0755); err != nil {
				return err
			}
		default:
			return err
		}
	}
	return nil
}
