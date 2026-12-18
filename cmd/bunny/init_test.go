package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cristatus/bunny/internal/paths"
)

// Desktop entries and completions live inside the root, so the shell has to be
// told about it via XDG_DATA_DIRS.
func TestInitSnippetDedupGuards(t *testing.T) {
	p := paths.At("/h/.bunny")
	bin, share := p.Bin(), p.Share()

	bash := initSnippet(p, "bash")
	if !strings.Contains(bash, `case ":$PATH:" in`) || !strings.Contains(bash, bin) {
		t.Error("bash: missing PATH dedup guard")
	}
	if !strings.Contains(bash, `case ":${XDG_DATA_DIRS:-}:" in`) || !strings.Contains(bash, share) {
		t.Error("bash: missing XDG_DATA_DIRS dedup guard")
	}
	if strings.Contains(bash, "fpath") {
		t.Error("bash: should not set fpath")
	}

	zsh := initSnippet(p, "zsh")
	if !strings.Contains(zsh, `case ":$PATH:" in`) {
		t.Error("zsh: missing PATH dedup guard")
	}
	if !strings.Contains(zsh, "fpath=(") || !strings.Contains(zsh, p.ZshCompletions()) {
		t.Error("zsh: missing fpath guard")
	}
	fish := initSnippet(p, "fish")
	if !strings.Contains(fish, "contains -- "+bin+" $PATH") {
		t.Error("fish: missing PATH guard")
	}
	// colon-joined, not space-joined:
	if !strings.Contains(fish, "set -gx XDG_DATA_DIRS "+share+":$XDG_DATA_DIRS") {
		t.Error("fish: XDG_DATA_DIRS must be colon-joined")
	}
}

// Every invocation resolves the root from $BUNNY_HOME, shims included, so the
// snippet has to re-establish a custom one. A snippet that only put the bin dir
// on PATH would give a fresh shell bunny's binary and shims while they all read
// ~/.bunny, where nothing is installed.
func TestInitSnippetCustomRootReexportsRoot(t *testing.T) {
	p := paths.At("/opt/bunny")
	for _, c := range []struct{ shell, want string }{
		{"bash", `[ -n "${BUNNY_HOME:-}" ] || export BUNNY_HOME=/opt/bunny`},
		{"zsh", `[ -n "${BUNNY_HOME:-}" ] || export BUNNY_HOME=/opt/bunny`},
		{"fish", `test -n "$BUNNY_HOME"; or set -gx BUNNY_HOME /opt/bunny`},
	} {
		snippet := initSnippet(p, c.shell)
		if !strings.Contains(snippet, c.want) {
			t.Errorf("%s: want %q in:\n%s", c.shell, c.want, snippet)
		}
		// The root has to be set before anything derived from it is used.
		if i, j := strings.Index(snippet, "BUNNY_HOME"), strings.Index(snippet, p.Bin()); i > j {
			t.Errorf("%s: root must be exported before the PATH prepend:\n%s", c.shell, snippet)
		}
	}
}

// ~/.bunny is found without being named, so the snippet must not export it:
// an exported default would override nothing and pin a value that a later
// $BUNNY_HOME in the session would have to fight.
func TestInitSnippetDefaultRootOmitsHome(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(paths.EnvHome, "")
	p, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	for _, shell := range []string{"bash", "zsh", "fish"} {
		snippet := initSnippet(p, shell)
		if strings.Contains(snippet, paths.EnvHome) {
			t.Errorf("%s: the default root should not set %s:\n%s", shell, paths.EnvHome, snippet)
		}
		if !strings.Contains(snippet, p.Bin()) || !strings.Contains(snippet, p.Share()) {
			t.Errorf("%s: missing PATH or XDG_DATA_DIRS entry:\n%s", shell, snippet)
		}
	}
	if fish := initSnippet(p, "fish"); !strings.Contains(fish, "fish_complete_path "+p.FishCompletions()) {
		t.Errorf("fish: completions must be reachable without XDG_DATA_DIRS at startup:\n%s", fish)
	}
}

// Unlike desktop entries and icons, man implementations do not search the
// XDG data dirs on their own, so MANPATH is the only lever.
func TestInitSnippetSetsManpath(t *testing.T) {
	p := paths.At("/h/.bunny")
	man := p.ManPages()
	if bash := initSnippet(p, "bash"); !strings.Contains(bash, `case ":${MANPATH:-}:" in`) || !strings.Contains(bash, man) {
		t.Errorf("bash: missing MANPATH dedup guard for %s:\n%s", man, bash)
	}
	if zsh := initSnippet(p, "zsh"); !strings.Contains(zsh, `case ":${MANPATH:-}:" in`) || !strings.Contains(zsh, man) {
		t.Errorf("zsh: missing MANPATH dedup guard for %s:\n%s", man, zsh)
	}
	if fish := initSnippet(p, "fish"); !strings.Contains(fish, "set -gx MANPATH "+man) {
		t.Errorf("fish: missing MANPATH guard for %s:\n%s", man, fish)
	}
}

// The snippet and the rc line are shell code with paths in them. A HOME or
// $BUNNY_HOME holding a space or a quote split PATH or broke the eval, and
// zsh's compinit guard left status 1 behind when compinit had not run, which a
// prompt showing $? reports on every new shell. Run each for real, sh
// included: it is what reads ~/.profile on a desktop without systemd.
func TestInitSnippetSurvivesTheShell(t *testing.T) {
	root := filepath.Join(t.TempDir(), `it's a $dir "x"`)
	p := paths.At(root)
	for _, shell := range []string{"bash", "zsh", "sh"} {
		exe, err := exec.LookPath(shell)
		if err != nil {
			t.Logf("%s not installed", shell)
			continue
		}
		args := []string{"-c", initSnippet(p, shell) + `rc=$?; printf '%s\n' "$rc" "$BUNNY_HOME" "${PATH%%:*}"`}
		if shell == "zsh" {
			args = append([]string{"-f"}, args...)
		}
		cmd := exec.Command(exe, args...)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", shell, err, out)
		}
		got := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
		if want := []string{"0", root, p.Bin()}; !slices.Equal(got, want) {
			t.Errorf("%s: status, BUNNY_HOME, first PATH entry = %q, want %q", shell, got, want)
		}

		// The rc line runs bunny from its own path, with the root pinned, and
		// evals what it prints.
		bunny := filepath.Join(root, "bin", "bunny")
		seen := filepath.Join(filepath.Dir(bunny), "seen")
		os.MkdirAll(filepath.Dir(bunny), 0755)
		os.WriteFile(bunny, []byte("#!/bin/sh\nprintf '%s' \"$BUNNY_HOME\" > \"$(dirname \"$0\")/seen\"\necho 'export EVALED=ran'\n"), 0755)
		line := exec.Command(exe, "-c", initEvalLine(root, bunny, shell)+`printf '%s\n' "$EVALED"`)
		line.Env = cmd.Env
		out, err = line.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "ran" {
			t.Errorf("%s: rc line gave %q, %v; want the snippet evaluated", shell, out, err)
		}
		if got, _ := os.ReadFile(seen); string(got) != root {
			t.Errorf("%s: bunny ran with BUNNY_HOME=%q, want %q", shell, got, root)
		}
	}
}

// Sourcing the snippet again, as a nested shell or a re-read rc does, must not
// grow the search paths. zsh's fpath guard kept a quoted path's quotes inside
// its (Ie) subscript, so for a path that needs quoting it never matched.
func TestInitSnippetIsIdempotentInZsh(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed")
	}
	p := paths.At(filepath.Join(t.TempDir(), `it's a dir`))
	snippet := initSnippet(p, "zsh")
	count := "t=" + shellWord(p.ZshCompletions()) + "; b=" + shellWord(p.Bin()) +
		`; n=0; for e in $fpath; do [[ "$e" == "$t" ]] && (( n += 1 )); done` +
		`; m=0; for e in $path; do [[ "$e" == "$b" ]] && (( m += 1 )); done; print $n $m`
	cmd := exec.Command(zsh, "-f", "-c", snippet+snippet+count)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "1 1" {
		t.Errorf("fpath and PATH entries after sourcing twice = %q, want \"1 1\"", got)
	}
}

// When compinit ran before the snippet, as oh-my-zsh does, the snippet has to
// register every completion in bunny's dir itself, replacing an existing one
// for the same command. Re-running compinit instead rebuilt the dump on every
// shell start, since its $fpath no longer matched the one the dump recorded.
func TestInitSnippetRegistersCompletionsAfterCompinit(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed")
	}
	p := paths.At(filepath.Join(t.TempDir(), `it's a dir`))
	dir := p.ZshCompletions()
	os.MkdirAll(dir, 0755)
	os.WriteFile(filepath.Join(dir, "_foo"), []byte("#compdef foo foo2\n_message foo\n"), 0644)
	os.WriteFile(filepath.Join(dir, "_gitx"), []byte("#compdef git\n"), 0644)
	os.WriteFile(filepath.Join(dir, "_helper"), []byte("#autoload\n"), 0644)
	os.WriteFile(filepath.Join(dir, "_foo.zwc"), []byte("#compdef bogus\n"), 0644)
	home := t.TempDir()
	dump := filepath.Join(home, "dump")
	script := "autoload -Uz compinit; compinit -d " + shellWord(dump) + "\n" +
		"touch -t 200001010000 " + shellWord(dump) + "\n" +
		initSnippet(p, "zsh") +
		`rc=$?; print $rc $_comps[foo] $_comps[foo2] $_comps[git] ${+_comps[bogus]} ${+functions[_helper]}` +
		"; [[ " + shellWord(dump) + " -nt " + shellWord(filepath.Join(home, ".")) + " ]] || print same"
	cmd := exec.Command(zsh, "-f", "-c", script)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got, want := strings.TrimSpace(string(out)), "0 _foo _foo _gitx 0 1\nsame"; got != want {
		t.Errorf("after compinit, snippet gave %q, want %q", got, want)
	}
	if strings.Contains(initSnippet(p, "zsh"), "compinit") {
		t.Error("zsh: snippet must not re-run compinit")
	}
}

// Registering a completion file that binds a key must not overwrite an
// existing user binding, matching compinit's -n behaviour.
func TestZshCompletionKeyBindingDoesNotOverrideUser(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed")
	}
	p := paths.At(t.TempDir())
	dir := p.ZshCompletions()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "_keytest"), []byte("#compdef -k complete-word ^X\n"), 0644); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	dump := filepath.Join(home, "dump")
	script := "autoload -Uz compinit; compinit -d " + shellWord(dump) + "\n" +
		"bindkey '^X' self-insert\n" +
		initSnippet(p, "zsh") +
		"bindkey '^X'\n"
	cmd := exec.Command(zsh, "-f", "-c", script)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); !strings.Contains(got, "self-insert") {
		t.Errorf("^X binding after snippet = %q, want the user's self-insert binding", got)
	}
}
