package installer

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A configured link follows install and update, goes on uninstall, and never
// replaces a path bunny did not make.
func TestInstallAndUninstallMaintainLinks(t *testing.T) {
	i := reviewInstaller(t)
	link := filepath.Join(t.TempDir(), "opt", "probe")
	i.Links = map[string]string{"probe": link}

	if err := i.Install(t.Context(), "probe", false, nil); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(link); err != nil || target != i.Paths.AppDir("probe") {
		t.Fatalf("link = %q, %v; want the install directory", target, err)
	}
	if err := i.Uninstall("probe", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("link should be gone after uninstall: %v", err)
	}
}

func TestInstallMaintainsLinksAcrossFilesystems(t *testing.T) {
	i := reviewInstaller(t)
	var rootStat unix.Stat_t
	must(t, unix.Stat(i.Paths.Root, &rootStat))

	// /dev/shm is normally a separate tmpfs. TestLinkStagesBesideItself
	// covers the same fix where there is no second filesystem.
	var parent string
	for _, candidate := range []string{"/dev/shm"} {
		var stat unix.Stat_t
		if err := unix.Stat(candidate, &stat); err != nil || stat.Dev == rootStat.Dev {
			continue
		}
		dir, err := os.MkdirTemp(candidate, ".bunny-link-test-")
		if err == nil {
			t.Cleanup(func() { os.RemoveAll(dir) })
			parent, err = filepath.Abs(dir)
			must(t, err)
			break
		}
	}
	if parent == "" {
		t.Skip("no writable second filesystem")
	}

	link := filepath.Join(parent, "probe")
	i.Links = map[string]string{"probe": link}
	must(t, i.Install(t.Context(), "probe", false, nil))
	if target, err := os.Readlink(link); err != nil || target != i.Paths.AppDir("probe") {
		t.Errorf("configured link = %q, %v; want the install directory", target, err)
	}
	entries, err := os.ReadDir(parent)
	must(t, err)
	if len(entries) != 1 || entries[0].Name() != "probe" {
		t.Errorf("unexpected entries in configured link directory: %v", entries)
	}
}

func TestSyncLinksLeavesForeignPaths(t *testing.T) {
	i := reviewInstaller(t)
	if err := i.Install(t.Context(), "probe", false, nil); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	userDir := filepath.Join(dir, "dir")
	userLink := filepath.Join(dir, "link")
	for _, err := range []error{os.Mkdir(userDir, 0755), os.Symlink("/elsewhere", userLink)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{userDir, userLink, filepath.Join(i.Paths.Root, "mine")} {
		if err := SyncLinks(i.Paths, i.State, map[string]string{"probe": path}); err == nil {
			t.Errorf("%s: expected a refusal", path)
		}
	}
	if target, _ := os.Readlink(userLink); target != "/elsewhere" {
		t.Errorf("a link bunny did not make was changed to %q", target)
	}
}

// Staging beside the link is what makes a cross-filesystem link work; this
// holds wherever the test runs. A leftover from a crash is replaced, and
// nothing stays behind.
func TestLinkStagesBesideItself(t *testing.T) {
	i := reviewInstaller(t)
	parent := t.TempDir()
	link := filepath.Join(parent, "probe")
	leftover := filepath.Join(parent, ".probe.bunny-tmp")
	must(t, os.Symlink("/stale", leftover))
	i.Links = map[string]string{"probe": link}
	must(t, i.Install(t.Context(), "probe", false, nil))
	if target, err := os.Readlink(link); err != nil || target != i.Paths.AppDir("probe") {
		t.Errorf("configured link = %q, %v; want the install directory", target, err)
	}
	entries, err := os.ReadDir(parent)
	must(t, err)
	if len(entries) != 1 || entries[0].Name() != "probe" {
		t.Errorf("unexpected entries beside the link: %v", entries)
	}
	if _, err := os.Lstat(filepath.Join(i.Paths.Staging(), "links")); !os.IsNotExist(err) {
		t.Errorf("a configured link must not stage under the root: %v", err)
	}
}

// A link path reached through a symlink into bunny's root is still inside it.
func TestSyncLinksRefusesRootThroughSymlink(t *testing.T) {
	i := reviewInstaller(t)
	must(t, i.Install(t.Context(), "probe", false, nil))
	alias := filepath.Join(t.TempDir(), "alias")
	must(t, os.Symlink(i.Paths.Root, alias))
	if err := SyncLinks(i.Paths, i.State, map[string]string{"probe": filepath.Join(alias, "mine")}); err == nil {
		t.Error("a link inside the root through a symlinked path must be refused")
	}
}
