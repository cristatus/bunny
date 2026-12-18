package installer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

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
