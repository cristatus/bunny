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

	// /dev/shm is normally a separate tmpfs. The checkout can also be on
	// a separate filesystem from the test's temporary directory.
	var parent string
	for _, candidate := range []string{"/dev/shm", "."} {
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
