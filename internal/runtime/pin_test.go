package runtime

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cristatus/bunny/internal/manifest"
)

// pinnedArgs runs the exec-time pin step on a plan and reads each
// /proc/self/fd source back to the path it opened.
func pinnedArgs(t *testing.T, plan sandboxPlan) []string {
	t.Helper()
	args, fds, err := pinSources(append(slices.Clone(plan.args), plan.tail...), plan.pin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeFDs(fds) })
	for i, arg := range args {
		if strings.HasPrefix(arg, "/proc/self/fd/") {
			if real, err := os.Readlink(arg); err == nil {
				args[i] = real
			}
		}
	}
	return args
}

func ephemeralPlan(t *testing.T, persist ...string) (sandboxPlan, string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	for _, rel := range persist {
		if err := os.MkdirAll(filepath.Join(home, rel), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(home, 0755); err != nil {
		t.Fatal(err)
	}
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "tool"},
		BinPath:  "/opt/tool/tool",
		Vars:     map[string]string{"data": root},
	}
	policy := finalized(t, &PackageSandbox{Home: "ephemeral", Persist: persist})
	plan, err := buildSandboxPlan(p, policy, "/work", t.TempDir(), sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	return plan, home
}

// The race the pin closes: a running instance swaps the checked home for a
// symlink to the host home between planning and bwrap starting.
func TestPinRefusesAHomeSwappedAfterPlanning(t *testing.T) {
	plan, home := ephemeralPlan(t)
	hostHome := t.TempDir()
	if err := os.Rename(home, home+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostHome, home); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pinSources(plan.args, plan.pin); err == nil {
		t.Fatal("a home swapped for a symlink after planning must be refused")
	}
}

func TestPinRefusesAPersistEntrySwappedOutOfHome(t *testing.T) {
	plan, home := ephemeralPlan(t, ".ssh")
	outside := t.TempDir()
	entry := filepath.Join(home, ".ssh")
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, entry); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pinSources(plan.args, plan.pin); err == nil {
		t.Fatal("a persist entry swapped for a symlink out of home must be refused")
	}
}

// Whatever was swapped in, the descriptor bwrap mounts is the one checked.
func TestPinMountsTheOpenedDirectories(t *testing.T) {
	plan, home := ephemeralPlan(t, ".claude/memory")
	args := pinnedArgs(t, plan)
	if indexSequence(args, []string{"--overlay-src", home, "--tmp-overlay", home}) < 0 {
		t.Errorf("overlay must seed from the pinned home: %v", args)
	}
	memory := filepath.Join(home, ".claude", "memory")
	if indexSequence(args, []string{"--bind", memory, memory}) < 0 {
		t.Errorf("persist must bind the pinned entry: %v", args)
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, pinPrefix) {
			t.Errorf("marker %q left in the bwrap argv", arg)
		}
	}
}

// Only this launch's marker is rewritten: a value that looks like one, from a
// package's env say, passes through untouched.
func TestPinIgnoresAnotherMarker(t *testing.T) {
	argv := []string{"--setenv", "X", pinPrefix + "0000-overlay", "/etc"}
	got, fds, err := pinSources(argv, newPinMarker())
	if err != nil || len(fds) != 0 || !slices.Equal(got, argv) {
		t.Errorf("foreign marker rewritten: %v, %d fds, %v", got, len(fds), err)
	}
}
