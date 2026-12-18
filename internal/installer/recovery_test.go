package installer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cristatus/bunny/internal/manifest"
	"github.com/cristatus/bunny/internal/state"
)

// After state commits, recovery finishes the side effects that ran only after
// the save in the killed process: seeding {data}, current links and links:.
func TestCommittedRecoveryRebuildsLinksAndSeedsData(t *testing.T) {
	i := reviewInstaller(t)
	m := i.Catalog.(*fakeCatalog).manifests["probe"]
	m.Prepare = []string{"seed"}
	m.Provides = "probe"
	i.Prepare = func(_ context.Context, workDir, _ string, _ map[string]string, _ []string, vars map[string]string) error {
		if err := noopPrepare(nil, workDir, "", nil, nil, vars); err != nil {
			return err
		}
		seed := filepath.Join(workDir, "seed", "conf")
		if err := os.MkdirAll(seed, 0755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(seed, "seed.txt"), []byte("seeded"), 0644)
	}
	link := filepath.Join(t.TempDir(), "opt", "probe")
	i.Links = map[string]string{"probe": link}
	i.SaveState = func(st *state.State, path string) error {
		if err := st.Save(path); err != nil {
			return err
		}
		panic("simulated process death after state commit")
	}
	func() { defer func() { _ = recover() }(); _ = i.Install(context.Background(), "probe", false, nil) }()

	if err := RecoverPendingInstall(i.Paths, i.Links); err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(i.Paths.AppData("probe"), "conf", "seed.txt")
	if data, err := os.ReadFile(seed); err != nil || string(data) != "seeded" {
		t.Errorf("recovery did not seed package data: %q, %v", data, err)
	}
	if target, err := os.Readlink(i.Paths.Current("probe")); err != nil || target != "../cli/probe" {
		t.Errorf("recovery did not rebuild current link: %q, %v", target, err)
	}
	if target, err := os.Readlink(link); err != nil || target != i.Paths.AppDir("probe") {
		t.Errorf("recovery did not rebuild configured link: %q, %v", target, err)
	}
	if _, err := os.Lstat(i.Paths.TransactionFile()); !os.IsNotExist(err) {
		t.Errorf("recovery left the transaction file: %v", err)
	}
}

func integrationTestInstaller(t *testing.T) *Installer {
	t.Helper()
	src := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(src, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	m := &manifest.Manifest{
		ID: "tool", Name: "Tool", Version: "1", Provides: "runtime",
		Sources:     []manifest.Source{{URL: "file://" + src, SHA256: sha256Of("x")}},
		Bin:         []manifest.Binary{{Name: "tool", Path: "{app}/tool"}},
		Prepare:     []string{"true"},
		Desktop:     []manifest.DesktopEntry{{ID: "tool.desktop", Name: "Tool", Exec: "tool"}},
		Completions: &manifest.Completions{Bash: "{app}/marker"},
	}
	return installerWith(t, map[string]*manifest.Manifest{"tool": m}, nil)
}

// Dying after an uninstall removed shims and desktop integration but before
// state committed must restore everything state still claims is installed.
func TestInterruptedUninstallBeforeStateCommitRestoresIntegration(t *testing.T) {
	i := integrationTestInstaller(t)
	if err := i.Install(context.Background(), "tool", false, nil); err != nil {
		t.Fatal(err)
	}
	shim := i.Paths.Shim("tool")
	desktopFile := filepath.Join(i.Paths.Desktop(), "tool.desktop")
	completion := filepath.Join(i.Paths.BashCompletions(), "marker")
	appDir := i.Paths.AppDir("tool")
	i.SaveState = func(_ *state.State, _ string) error {
		panic("simulated process death before uninstall state commit")
	}
	func() {
		defer func() { _ = recover() }()
		_ = i.Uninstall("tool", false)
	}()
	if err := RecoverPendingInstall(i.Paths, i.Links); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(shim); err != nil || target != i.Paths.BunnyBinary() {
		t.Errorf("shim was not restored: %q, %v", target, err)
	}
	if _, err := os.Stat(desktopFile); err != nil {
		t.Errorf("desktop entry was not restored: %v", err)
	}
	if _, err := os.Stat(completion); err != nil {
		t.Errorf("completion was not restored: %v", err)
	}
	if _, err := os.Lstat(appDir); err != nil {
		t.Errorf("package link was not restored: %v", err)
	}
	reloaded, err := state.LoadAt(i.Paths.StateFile(), i.Paths.Root)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.IsInstalled("tool") {
		t.Error("state lost the installed package")
	}
	if _, err := os.Lstat(i.Paths.TransactionFile()); !os.IsNotExist(err) {
		t.Errorf("recovery left the transaction file: %v", err)
	}
}

// Dying after state committed an uninstall must finish removing the package's
// tree, metadata, links and purged data.
func TestInterruptedUninstallAfterStateCommitFinishesCleanup(t *testing.T) {
	i := integrationTestInstaller(t)
	link := filepath.Join(t.TempDir(), "opt", "tool")
	i.Links = map[string]string{"tool": link}
	if err := i.Install(context.Background(), "tool", false, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(i.Paths.AppData("tool"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(i.Paths.AppData("tool"), "config"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	appDir := i.Paths.AppDir("tool")
	save := i.SaveState
	i.SaveState = func(st *state.State, path string) error {
		if err := save(st, path); err != nil {
			return err
		}
		panic("simulated process death after uninstall state commit")
	}
	func() {
		defer func() { _ = recover() }()
		_ = i.Uninstall("tool", true)
	}()
	if err := RecoverPendingInstall(i.Paths, i.Links); err != nil {
		t.Fatal(err)
	}
	reloaded, err := state.LoadAt(i.Paths.StateFile(), i.Paths.Root)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.IsInstalled("tool") {
		t.Error("committed uninstall was rolled back")
	}
	for _, gone := range []string{
		appDir,
		i.Paths.PackageStore("tool"),
		i.Paths.ManifestFile("tool"),
		i.Paths.AppData("tool"),
		i.Paths.Current("runtime"),
		link,
	} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("committed uninstall did not remove %s: %v", gone, err)
		}
	}
	if _, err := os.Lstat(i.Paths.TransactionFile()); !os.IsNotExist(err) {
		t.Errorf("recovery left the transaction file: %v", err)
	}
}
