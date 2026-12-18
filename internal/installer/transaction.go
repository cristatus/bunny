package installer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/charmbracelet/log"

	"github.com/cristatus/bunny/internal/desktop"
	"github.com/cristatus/bunny/internal/fsutil"
	"github.com/cristatus/bunny/internal/manifest"
	"github.com/cristatus/bunny/internal/paths"
	"github.com/cristatus/bunny/internal/state"
)

const (
	transactionInstall   = "install"
	transactionUninstall = "uninstall"
)

// installTransaction records the files changed outside the staged package tree.
// The saved state bytes are the commit marker: state.Save replaces the file
// atomically, so recovery can distinguish a committed install or uninstall
// from a rollback.
type installTransaction struct {
	Op                                          string
	ID, FinalDir, StoreDir, WorkDir, NewVersion string
	// StoreExisted marks a reinstall of the same version, whose earlier
	// tree waits at Backup until the install commits.
	StoreExisted bool
	Backup       string
	Purge        bool
	StateBefore  []byte
	// Link is the package's path as it was: the link to the previous
	// version, or missing for a first install.
	Link        fileRecord
	Manifest    fileRecord
	Shims       []fileRecord
	Integration []fileRecord
}

type fileRecord struct {
	Path, Kind, Target string
	Data               []byte
	Mode               os.FileMode
}

func captureFile(path string) (fileRecord, error) {
	r := fileRecord{Path: path, Kind: "missing"}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		r.Kind = "symlink"
		r.Target, err = os.Readlink(path)
		return r, err
	}
	if !info.Mode().IsRegular() {
		return r, fmt.Errorf("transaction path %s is not a file", path)
	}
	r.Kind = "regular"
	r.Mode = info.Mode().Perm()
	r.Data, err = os.ReadFile(path)
	return r, err
}

func (r fileRecord) restore() error {
	switch r.Kind {
	case "missing":
		if err := os.Remove(r.Path); err != nil && !os.IsNotExist(err) {
			return err
		}
	case "regular":
		if info, err := os.Lstat(r.Path); err == nil && info.Mode().IsRegular() && info.Mode().Perm() == r.Mode {
			if data, err := os.ReadFile(r.Path); err == nil && bytes.Equal(data, r.Data) {
				return nil
			}
		}
		return fsutil.WriteFile(r.Path, r.Data, r.Mode)
	case "symlink":
		if target, err := os.Readlink(r.Path); err == nil && target == r.Target {
			return nil
		}
		if err := os.Remove(r.Path); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(r.Path), 0755); err != nil {
			return err
		}
		return os.Symlink(r.Target, r.Path)
	default:
		return fmt.Errorf("unknown transaction file type %q", r.Kind)
	}
	return nil
}

func (j *installTransaction) save(p *paths.Paths) error {
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return fsutil.WriteFile(p.TransactionFile(), data, 0600)
}

func startInstallTransaction(i *Installer, id, finalDir, workDir, newVersion string, shimNames []string) (*installTransaction, error) {
	stateBefore, err := os.ReadFile(i.Paths.StateFile())
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	manifestBefore, err := captureFile(i.Paths.ManifestFile(id))
	if err != nil {
		return nil, err
	}
	link, err := captureFile(finalDir)
	if err != nil {
		return nil, err
	}
	j := &installTransaction{ID: id, FinalDir: finalDir, StoreDir: i.Paths.VersionDir(id, newVersion),
		Backup: filepath.Join(i.Paths.StagingDir(id), "replaced"), WorkDir: workDir, NewVersion: newVersion,
		StateBefore: stateBefore, Link: link, Manifest: manifestBefore}
	if _, err := os.Lstat(j.StoreDir); err == nil {
		j.StoreExisted = true
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	for _, name := range shimNames {
		record, err := captureFile(i.Paths.Shim(name))
		if err != nil {
			return nil, err
		}
		j.Shims = append(j.Shims, record)
	}
	if err := j.save(i.Paths); err != nil {
		return nil, err
	}
	return j, nil
}

// captureIntegration runs after placement, when directory man entries can be
// enumerated, and before any shared integration file is changed.
func (j *installTransaction) captureIntegration(i *Installer, old, next *manifest.Manifest) error {
	pathsToSave := map[string]bool{}
	for _, path := range i.ownedFiles(j.ID, old) {
		pathsToSave[path] = true
	}
	for _, m := range []*manifest.Manifest{old, next} {
		if m == nil {
			continue
		}
		for _, entry := range m.Desktop {
			pathsToSave[filepath.Join(i.Paths.Desktop(), entry.ID)] = true
		}
	}
	if next != nil {
		vars := i.Paths.VarsAt(j.ID, next.Version, j.FinalDir)
		for path := range desktop.ManagedFiles(i.Paths, next, vars) {
			pathsToSave[path] = true
		}
		for _, raw := range next.Man {
			src := manifest.Expand(raw, vars)
			if manifest.ManSection(src) != "" {
				continue
			}
			entries, err := os.ReadDir(src)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				if section := manifest.ManSection(entry.Name()); section != "" {
					pathsToSave[filepath.Join(i.Paths.ManPages(), "man"+section, entry.Name())] = true
				}
			}
		}
	}
	names := make([]string, 0, len(pathsToSave))
	for path := range pathsToSave {
		names = append(names, path)
	}
	sort.Strings(names)
	for _, path := range names {
		record, err := captureFile(path)
		if err != nil {
			return err
		}
		j.Integration = append(j.Integration, record)
	}
	return j.save(i.Paths)
}

// startUninstallTransaction journals everything uninstall can change before
// state commits: the package link, the shims it may remove (or a fallback may
// add), and its desktop integration.
func startUninstallTransaction(i *Installer, id string, old *manifest.Manifest, shimNames []string, purge bool) (*installTransaction, error) {
	stateBefore, err := os.ReadFile(i.Paths.StateFile())
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	finalDir := i.Paths.AppDir(id)
	link, err := captureFile(finalDir)
	if err != nil {
		return nil, err
	}
	j := &installTransaction{
		Op:          transactionUninstall,
		ID:          id,
		FinalDir:    finalDir,
		Purge:       purge,
		StateBefore: stateBefore,
		Link:        link,
	}
	for _, name := range shimNames {
		record, err := captureFile(i.Paths.Shim(name))
		if err != nil {
			return nil, err
		}
		j.Shims = append(j.Shims, record)
	}
	if err := j.save(i.Paths); err != nil {
		return nil, err
	}
	if err := j.captureIntegration(i, old, nil); err != nil {
		_ = os.Remove(i.Paths.TransactionFile())
		return nil, err
	}
	return j, nil
}

// isNewTree reports whether path holds this transaction's package and version.
func (j *installTransaction) isNewTree(path string) bool {
	marker, err := readPackageMarker(path)
	return err == nil && marker.ID == j.ID && marker.Version == j.NewVersion
}

// isOwnTree reports whether path holds a tree of this transaction's package.
func (j *installTransaction) isOwnTree(path string) bool {
	marker, err := readPackageMarker(path)
	return err == nil && marker.ID == j.ID
}

// RecoverPendingInstall must run while the mutation lock is held. It either
// finishes cleanup for committed state or restores every pre-commit artifact.
// links are the configured links to rebuild when state had already committed.
func RecoverPendingInstall(p *paths.Paths, links map[string]string) error {
	data, err := os.ReadFile(p.TransactionFile())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var j installTransaction
	if err := json.Unmarshal(data, &j); err != nil {
		return fmt.Errorf("read install transaction: %w", err)
	}
	if err := manifest.ValidateID(j.ID); err != nil {
		return err
	}
	if j.Op == transactionUninstall {
		return recoverPendingUninstall(p, links, &j)
	}
	if j.Op != "" && j.Op != transactionInstall {
		return fmt.Errorf("unknown transaction operation %q", j.Op)
	}
	current, err := os.ReadFile(p.StateFile())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	backup := j.Backup
	if !bytes.Equal(current, j.StateBefore) {
		// State is the durable commit. What it replaced may still await deletion.
		if !j.isNewTree(j.StoreDir) {
			return fmt.Errorf("committed transaction destination %s is inconsistent", j.StoreDir)
		}
		// The install is committed; a backup that will not go away is litter
		// for bunny clean, not a reason to refuse every later command.
		if j.isOwnTree(backup) {
			if err := removeOwnedTree(backup); err != nil {
				log.Warn("Failed to remove the replaced version; bunny clean retries it", "path", backup, "error", err)
			}
		}
		// Finish the post-commit work the killed process may not have reached.
		if err := seedData(filepath.Join(j.WorkDir, "seed"), p.AppData(j.ID)); err != nil {
			log.Warn("Failed to seed package data during recovery", "package", j.ID, "error", err)
		}
		st, err := state.LoadAt(p.StateFile(), p.Root)
		if err != nil {
			return fmt.Errorf("load state for committed transaction: %w", err)
		}
		kp := p.WithKinds(st.KindOf)
		if err := SyncCurrent(kp, st); err != nil {
			log.Warn("Failed to update current links during recovery", "error", err)
		}
		if err := SyncLinks(kp, st, links); err != nil {
			log.Warn("Failed to update configured links during recovery", "error", err)
		}
	} else {
		if err := j.Link.restore(); err != nil {
			return err
		}
		switch {
		case j.isOwnTree(backup):
			if j.isNewTree(j.StoreDir) {
				if err := removeOwnedTree(j.StoreDir); err != nil {
					return err
				}
			}
			if err := os.Rename(backup, j.StoreDir); err != nil {
				return err
			}
		case !j.StoreExisted && j.isNewTree(j.StoreDir):
			if err := removeOwnedTree(j.StoreDir); err != nil {
				return err
			}
		}
		for _, record := range j.Integration {
			if err := record.restore(); err != nil {
				return err
			}
		}
		for _, record := range j.Shims {
			if err := record.restore(); err != nil {
				return err
			}
		}
		if err := j.Manifest.restore(); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(j.WorkDir); err != nil {
		return err
	}
	_ = os.Remove(filepath.Dir(j.WorkDir)) // the package's staging dir, once empty
	if err := os.Remove(p.TransactionFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func recoverPendingUninstall(p *paths.Paths, links map[string]string, j *installTransaction) error {
	current, err := os.ReadFile(p.StateFile())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if bytes.Equal(current, j.StateBefore) {
		if err := restorePendingUninstall(p, j); err != nil {
			return err
		}
	} else {
		if err := finishPendingUninstall(p, links, j); err != nil {
			return err
		}
	}
	if err := os.Remove(p.TransactionFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func restorePendingUninstall(p *paths.Paths, j *installTransaction) error {
	if err := j.Link.restore(); err != nil {
		return fmt.Errorf("restore package link: %w", err)
	}
	for _, record := range j.Integration {
		if err := record.restore(); err != nil {
			return fmt.Errorf("restore integration %s: %w", record.Path, err)
		}
	}
	for _, record := range j.Shims {
		if err := record.restore(); err != nil {
			return fmt.Errorf("restore shim %s: %w", record.Path, err)
		}
	}
	trash := filepath.Join(p.StagingDir(j.ID), "removed")
	if err := os.Remove(trash); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear staged package link: %w", err)
	}
	_ = os.Remove(filepath.Dir(trash))
	return nil
}

func finishPendingUninstall(p *paths.Paths, links map[string]string, j *installTransaction) error {
	removed := &removalPlacement{
		id:       j.ID,
		store:    p.PackageStore(j.ID),
		finalDir: j.FinalDir,
		trashDir: filepath.Join(p.StagingDir(j.ID), "removed"),
	}
	if err := removed.Commit(); err != nil {
		return fmt.Errorf("finish package removal: %w", err)
	}
	st, err := state.LoadAt(p.StateFile(), p.Root)
	if err != nil {
		return fmt.Errorf("load state for committed uninstall: %w", err)
	}
	kp := p.WithKinds(st.KindOf)
	if err := SyncCurrent(kp, st); err != nil {
		return fmt.Errorf("update current links: %w", err)
	}
	if err := SyncLinks(kp, st, links); err != nil {
		return fmt.Errorf("update configured links: %w", err)
	}
	if err := os.Remove(p.ManifestFile(j.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove cached manifest: %w", err)
	}
	if err := os.RemoveAll(p.AppDownloadCache(j.ID)); err != nil {
		return fmt.Errorf("remove cached downloads: %w", err)
	}
	if legacy := legacyDownloadCache(p, j.ID); legacy != "" {
		if err := os.RemoveAll(legacy); err != nil {
			return fmt.Errorf("remove legacy cached downloads: %w", err)
		}
	}
	if j.Purge {
		if err := os.RemoveAll(p.AppData(j.ID)); err != nil {
			return fmt.Errorf("remove app data: %w", err)
		}
	}
	return nil
}
