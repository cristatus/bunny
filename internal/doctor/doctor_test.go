package doctor

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cristatus/bunny/internal/config"
	"github.com/cristatus/bunny/internal/paths"
	"github.com/cristatus/bunny/internal/shim"
)

// requireBwrap skips when bwrap is unavailable, as it is in minimal CI images
// and inside containers without user namespaces.
func requireBwrap(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bwrap unavailable:", err)
	}
}

type stubPinState struct {
	installed map[string]bool
	provides  map[string]string
	versions  map[string]string
}

func (s *stubPinState) IsInstalled(id string) bool { return s.installed[id] }
func (s *stubPinState) VersionOf(id string) string { return s.versions[id] }
func (s *stubPinState) ProvidesOf(id string) string {
	if v, ok := s.provides[id]; ok {
		return v
	}
	return strings.Split(id, "-")[0]
}

func TestLayoutCheckOK(t *testing.T) {
	r := layoutCheck(paths.At(t.TempDir()))
	if r.Severity != OK {
		t.Errorf("expected OK, got %+v", r)
	}
}

// Roots are created lazily, so an absent one is not yet a problem.
func TestLayoutCheckMissingRootIsOK(t *testing.T) {
	r := layoutCheck(paths.At(filepath.Join(t.TempDir(), "missing")))
	if r.Severity != OK {
		t.Errorf("expected OK for a not-yet-created root, got %+v", r)
	}
}

// A root occupied by a regular file is a real problem, and the check should
// say which one rather than reporting a single opaque root.
func TestLayoutCheckRootIsAFile(t *testing.T) {
	p := paths.At(t.TempDir())
	if err := os.WriteFile(p.Cache(), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	r := layoutCheck(p)
	if r.Severity != Fail {
		t.Fatalf("expected Fail, got %+v", r)
	}
	if !strings.Contains(r.Detail, p.Cache()) {
		t.Errorf("detail should name the offending root, got %q", r.Detail)
	}
}

func TestPathCheckContains(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin")
	r := pathOnPathCheck(bin)
	if r.Severity != OK {
		t.Errorf("expected OK, got %+v", r)
	}
}

func TestPathCheckMissing(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	r := pathOnPathCheck("/some/other/dir")
	if r.Severity != Warn {
		t.Errorf("expected Warn, got %+v", r)
	}
}

// Only names state manages are judged. A dangling link someone else put in
// the bin dir is not a broken bunny shim, and a managed shim
// that was deleted outright is missing even though nothing in the directory
// looks wrong.
func TestShimsCheckJudgesOnlyManagedNames(t *testing.T) {
	p := paths.At(t.TempDir())
	if err := os.MkdirAll(p.Bin(), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", p.Bin())
	bunny := filepath.Join(p.Bin(), "bunny")
	os.WriteFile(bunny, []byte{}, 0755)
	os.Symlink(bunny, filepath.Join(p.Bin(), "node"))
	os.Symlink("/nowhere/pipx-tool", filepath.Join(p.Bin(), "httpie")) // another tool's stale link

	if r := ShimsCheck(p, &stubShimState{commands: []string{"node"}}); r.Severity != OK {
		t.Errorf("a foreign dangling link must not fail the check: %+v", r)
	}
	r := ShimsCheck(p, &stubShimState{commands: []string{"node", "npm"}})
	if r.Severity != Fail || !strings.Contains(r.Detail, "npm") {
		t.Errorf("a managed shim that is gone must be reported: %+v", r)
	}
}

// A managed command can be installed and bunny's, yet never run: an earlier
// PATH entry resolves it first.
func TestShimsCheckWarnsWhenAnEarlierPathEntryWins(t *testing.T) {
	p := paths.At(t.TempDir())
	if err := os.MkdirAll(p.Bin(), 0755); err != nil {
		t.Fatal(err)
	}
	bunny := filepath.Join(p.Bin(), "bunny")
	os.WriteFile(bunny, []byte{}, 0755)
	os.Symlink(bunny, filepath.Join(p.Bin(), "node"))
	system := t.TempDir()
	os.WriteFile(filepath.Join(system, "node"), []byte("#!/bin/sh\n"), 0755)
	t.Setenv("PATH", system+string(os.PathListSeparator)+p.Bin())

	r := ShimsCheck(p, &stubShimState{commands: []string{"node"}})
	if r.Severity != Warn || !strings.Contains(r.Detail, filepath.Join(system, "node")) {
		t.Errorf("a shadowed shim must be reported with what wins: %+v", r)
	}
}

type stubShimState struct {
	commands, global []string
}

func (s *stubShimState) CommandNames() []string       { return s.commands }
func (s *stubShimState) GlobalCommandNames() []string { return s.global }

func TestShimsCheckAllOwnedIsOK(t *testing.T) {
	root := t.TempDir()
	p := paths.At(root)
	if err := os.MkdirAll(p.Bin(), 0755); err != nil {
		t.Fatal(err)
	}
	bunny := filepath.Join(p.Bin(), "bunny")
	os.WriteFile(bunny, []byte{}, 0755)
	os.Symlink(bunny, filepath.Join(p.Bin(), "node"))
	t.Setenv("PATH", p.Bin())

	r := ShimsCheck(p, &stubShimState{commands: []string{"node"}})
	if r.Severity != OK {
		t.Errorf("expected OK, got %+v", r)
	}
}

// A foreign symlink occupying a name Bunny's state says it manages — e.g.
// corepack's own install script overwriting the pnpm shim — is exactly the
// case a directory scan cannot see, since the name still resolves; it's just not
// resolving to Bunny.
func TestShimsCheckDetectsForeignFile(t *testing.T) {
	root := t.TempDir()
	p := paths.At(root)
	if err := os.MkdirAll(p.Bin(), 0755); err != nil {
		t.Fatal(err)
	}
	bunny := filepath.Join(p.Bin(), "bunny")
	os.WriteFile(bunny, []byte{}, 0755)
	os.Symlink(bunny, filepath.Join(p.Bin(), "node"))

	foreign := filepath.Join(root, "corepack-pnpm")
	os.WriteFile(foreign, []byte{}, 0755)
	os.Symlink(foreign, filepath.Join(p.Bin(), "pnpm"))

	r := ShimsCheck(p, &stubShimState{commands: []string{"node"}, global: []string{"pnpm"}})
	if r.Severity != Fail {
		t.Fatalf("expected Fail, got %+v", r)
	}
	if !strings.Contains(r.Detail, "pnpm") {
		t.Errorf("expected detail to name pnpm, got %q", r.Detail)
	}
	if r.Fix == "" {
		t.Error("expected a Fix suggestion")
	}
}

// withExecutable points the check at a binary of the test's choosing.
func withExecutable(t *testing.T, path string) {
	t.Helper()
	prev := executable
	executable = func() (string, error) { return path, nil }
	t.Cleanup(func() { executable = prev })
}

func TestStrayBinaryCheckInResolvedBinIsOK(t *testing.T) {
	p := paths.At(t.TempDir())
	withExecutable(t, p.BunnyBinary())
	if r := strayBinaryCheck(p); r.Severity != OK {
		t.Errorf("a binary in the resolved bin dir is fine, got %+v", r)
	}
}

// A build in a source tree sits outside every layout, which is not a problem.
func TestStrayBinaryCheckOutsideAnyLayoutIsOK(t *testing.T) {
	build := filepath.Join(t.TempDir(), "bin", "bunny")
	if err := os.MkdirAll(filepath.Dir(build), 0755); err != nil {
		t.Fatal(err)
	}
	withExecutable(t, build)
	if r := strayBinaryCheck(paths.At(t.TempDir())); r.Severity != OK {
		t.Errorf("a build outside any layout should not warn, got %+v", r)
	}
}

// The failure this exists for: a single-root install reached from a shell with
// no $BUNNY_HOME, where every other check passes against an empty XDG layout.
func TestStrayBinaryCheckWarnsForAnotherRoot(t *testing.T) {
	root := t.TempDir()
	other := paths.At(root)
	for _, dir := range []string{other.Bin(), other.State()} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(other.StateFile(), []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	withExecutable(t, other.BunnyBinary())

	// Resolved root: somewhere else entirely, as an unset $BUNNY_HOME gives.
	r := strayBinaryCheck(paths.At(t.TempDir()))
	if r.Severity != Warn {
		t.Fatalf("expected a warning, got %+v", r)
	}
	if !strings.Contains(r.Detail, root) {
		t.Errorf("detail should name the install it belongs to: %q", r.Detail)
	}
	if !strings.Contains(r.Fix, paths.EnvHome+"="+root) {
		t.Errorf("fix should point at the root: %q", r.Fix)
	}
}

func TestUserNamespaceCheckOK(t *testing.T) {
	requireBwrap(t)
	r := userNamespaceCheck()
	if r.Severity != OK {
		t.Errorf("expected OK when bwrap can create an unprivileged sandbox, got %+v", r)
	}
}

func TestOverlayCheckOK(t *testing.T) {
	requireBwrap(t)
	r := overlayCheck()
	if r.Severity != OK {
		t.Errorf("expected OK when bwrap can build an unprivileged overlay, got %+v", r)
	}
}

func TestSandboxNeedsFromDetectsEphemeral(t *testing.T) {
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"claude": {SandboxPolicy: config.SandboxPolicy{Home: "ephemeral", Persist: []string{".claude/memory"}}},
	}}}
	needs := SandboxNeedsFrom(cfg)
	if !needs.Ephemeral {
		t.Errorf("expected an ephemeral home to be detected: %+v", needs)
	}
	if needs.Private || needs.Egress || needs.HardenedDBus {
		t.Errorf("unrelated needs must stay false: %+v", needs)
	}
}

func TestSandboxToolingChecksIncludesOverlay(t *testing.T) {
	results := SandboxToolingChecks(SandboxNeeds{Ephemeral: true})
	found := false
	for _, r := range results {
		if r.Name == "overlay" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected an overlay row when a policy needs ephemeral: %+v", results)
	}
}

func TestRunAllProducesAllChecks(t *testing.T) {
	results := RunAll(paths.At(t.TempDir()), []CatalogSource{
		{Name: "local", Location: t.TempDir(), Checkout: true, Present: true},
		{Name: "remote", Location: "https://example.com/cat"},
	})
	if len(results) < 5 {
		t.Errorf("expected several checks, got %d", len(results))
	}
}

func TestPinResolutionNoFile(t *testing.T) {
	if got := PinResolution(&stubPinState{}, t.TempDir()); got != nil {
		t.Errorf("expected nil for no .bunny-version, got %+v", got)
	}
}

func TestPinResolutionMixedSatisfaction(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, shim.ProjectVersionFile), []byte("jdk 21\nnode 23\n"), 0644)
	state := &stubPinState{installed: map[string]bool{"jdk-21": true}}

	results := PinResolution(state, dir)
	if len(results) != 2 {
		t.Fatalf("want 2 pin results, got %d: %+v", len(results), results)
	}
	// jdk pin: installed → OK, naming the file that set it
	if results[0].Name != "Pin (jdk)" || results[0].Severity != OK || !strings.Contains(results[0].Detail, dir) {
		t.Errorf("jdk pin should be OK with its source: %+v", results[0])
	}
	// node pin: not installed → Fail with install hint
	if results[1].Severity != Fail {
		t.Errorf("node pin should be Fail: %+v", results[1])
	}
	if !strings.Contains(results[1].Fix, "bunny install node-23") {
		t.Errorf("missing install hint in Fix: %q", results[1].Fix)
	}
}

func TestPathCheckCarriesFix(t *testing.T) {
	// A bin dir guaranteed not on PATH.
	r := pathOnPathCheck("/definitely/not/on/path/bunny-xyz")
	if r.Severity == OK {
		t.Skip("bin dir unexpectedly on PATH")
	}
	if !strings.Contains(r.Fix, "bunny setup") {
		t.Fatalf("PATH check Fix = %q, want it to mention 'bunny setup'", r.Fix)
	}
}

// Every catalog gets its own row, in resolution order.
func TestCatalogChecksReportEverySource(t *testing.T) {
	present := t.TempDir()
	absent := filepath.Join(t.TempDir(), "nope")
	results := catalogChecks([]CatalogSource{
		{Name: "axelor", Location: absent, Checkout: true},
		{Name: "vendored", Location: present, Checkout: true, Present: true},
		{Name: "upstream", Location: "https://example.com/cat"},
	})
	if len(results) != 3 {
		t.Fatalf("expected one row per source, got %+v", results)
	}
	want := []struct{ name, detail string }{
		{"catalog:axelor", "(absent)"},
		{"catalog:vendored", "local:"},
		{"catalog:upstream", "remote: https://example.com/cat"},
	}
	for i, w := range want {
		if results[i].Name != w.name || !strings.Contains(results[i].Detail, w.detail) {
			t.Errorf("row %d = %+v, want %s containing %q", i, results[i], w.name, w.detail)
		}
		if results[i].Severity != OK {
			t.Errorf("row %d: a missing checkout is normal while another catalog serves: %+v", i, results[i])
		}
	}
}

// A missing checkout with nothing to fall back on leaves no catalog at all.
func TestCatalogChecksWarnWhenNothingCanServe(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "nope")
	results := catalogChecks([]CatalogSource{{Name: "axelor", Location: absent, Checkout: true}})
	if len(results) != 1 || results[0].Severity != Warn {
		t.Errorf("expected a warning, got %+v", results)
	}
}

func TestPinResolutionRejectsInvalidPackagePins(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, shim.ProjectVersionFile), []byte("jdk corretto-21@21.0.4+7\n"), 0644); err != nil {
		t.Fatal(err)
	}
	got := PinResolution(&stubPinState{}, dir)
	if len(got) != 1 || got[0].Severity != Fail || !strings.Contains(got[0].Detail, "invalid pin") {
		t.Fatalf("invalid pin accepted: %v", got)
	}
}

func TestPinResolutionReportsInvalidFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, shim.ProjectVersionFile), 0755); err != nil {
		t.Fatal(err)
	}
	if got := PinResolution(&stubPinState{}, dir); len(got) != 1 || got[0].Severity != Fail {
		t.Fatalf("invalid file hidden: %+v", got)
	}
}

type stubInstalled map[string]bool

func (s stubInstalled) IsInstalled(id string) bool { return s[id] }

// A policy only fails when the package is next launched, which can be weeks
// after the config or the filesystem changed underneath it. Doctor exists to
// pull that failure forward.
func TestSandboxPolicyChecksCatchAMissingHidePath(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "credentials")
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"code": {SandboxPolicy: config.SandboxPolicy{Hide: []string{gone}}},
	}}}

	results := SandboxPolicyChecks(cfg, stubInstalled{"code": true})
	if len(results) != 1 || results[0].Severity != Fail {
		t.Fatalf("a hide path that no longer exists must fail: %+v", results)
	}
	if !strings.Contains(results[0].Detail, gone) {
		t.Errorf("the row must name the path: %+v", results[0])
	}
	if results[0].Fix != "bunny run --explain code" {
		t.Errorf("the fix must reproduce the failure in full: %+v", results[0])
	}
}

func TestSandboxPolicyChecksPassAResolvablePolicy(t *testing.T) {
	present := t.TempDir()
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"code":   {SandboxPolicy: config.SandboxPolicy{Hide: []string{present}}},
		"claude": {},
	}}}

	results := SandboxPolicyChecks(cfg, stubInstalled{"code": true, "claude": true})
	if len(results) != 1 || results[0].Severity != OK {
		t.Fatalf("resolvable policies must pass: %+v", results)
	}
	if !strings.Contains(results[0].Detail, "2 armed") {
		t.Errorf("the row must count what it checked: %+v", results[0])
	}
}

// An entry for a package that was uninstalled is dead config: it arms
// nothing, and the user should hear it once rather than wonder why the
// policy never applies.
func TestSandboxPolicyChecksReportAnUninstalledArmedPackage(t *testing.T) {
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"ghost": {},
	}}}

	results := SandboxPolicyChecks(cfg, stubInstalled{})
	if len(results) != 2 || results[1].Severity != Warn {
		t.Fatalf("an uninstalled armed package must warn: %+v", results)
	}
	if !strings.Contains(results[1].Detail, "ghost") || results[0].Severity != OK {
		t.Errorf("unexpected rows: %+v", results)
	}
}

func TestSandboxPolicyChecksSayWhenNothingIsArmed(t *testing.T) {
	results := SandboxPolicyChecks(&config.Config{}, stubInstalled{})
	if len(results) != 1 || results[0].Severity != OK || !strings.Contains(results[0].Detail, "no packages armed") {
		t.Fatalf("an unarmed config must say so plainly: %+v", results)
	}
}

// PATH entries are compared cleaned: a trailing slash names the same
// directory and must not read as missing.
func TestPathCheckIgnoresATrailingSlash(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/home/u/.bunny/bin/")
	if r := pathOnPathCheck("/home/u/.bunny/bin"); r.Severity != OK {
		t.Errorf("got %+v, want OK", r)
	}
}

// With the bin dir not on PATH at all, every lookup finds some other copy of
// the command. That is the PATH check's finding, not shadowing.
func TestShimsCheckSkipsShadowingWhenBinIsNotOnPath(t *testing.T) {
	p := paths.At(t.TempDir())
	if err := os.MkdirAll(p.Bin(), 0755); err != nil {
		t.Fatal(err)
	}
	bunny := filepath.Join(p.Bin(), "bunny")
	os.WriteFile(bunny, []byte{}, 0755)
	os.Symlink(bunny, filepath.Join(p.Bin(), "node"))
	elsewhere := t.TempDir()
	os.WriteFile(filepath.Join(elsewhere, "node"), []byte("#!/bin/sh\n"), 0755)
	t.Setenv("PATH", elsewhere)

	if r := ShimsCheck(p, &stubShimState{commands: []string{"node"}}); r.Severity != OK {
		t.Errorf("got %+v, want OK: the bin dir is not on PATH to be shadowed", r)
	}
}

func TestLinksCheck(t *testing.T) {
	p := paths.At(t.TempDir()).WithKinds(func(string) string { return "sdk" })
	dir := t.TempDir()
	st := &stubPinState{installed: map[string]bool{"jdk-21": true}}
	link := filepath.Join(dir, "jdk")

	if got := LinksCheck(p, st, map[string]string{"jdk-21": link}); got[0].Severity != Warn {
		t.Errorf("missing link: %v, want a warning", got[0])
	}
	if err := os.Symlink(p.InstallDir("jdk-21", "sdk"), link); err != nil {
		t.Fatal(err)
	}
	if got := LinksCheck(p, st, map[string]string{"jdk-21": link}); got[0].Severity != OK {
		t.Errorf("owned link: %v, want OK", got[0])
	}
	if got := LinksCheck(p, st, map[string]string{"node-22": link}); got[0].Severity != Fail {
		t.Errorf("link to another package: %v, want a failure", got[0])
	}
	if got := LinksCheck(p, st, nil); got != nil {
		t.Errorf("no links configured: %v, want no row", got)
	}
	// An uninstalled package's stale bunny-owned link must not read as OK.
	if got := LinksCheck(p, &stubPinState{}, map[string]string{"jdk-21": link}); got[0].Severity != Warn || !strings.Contains(got[0].Detail, "stale") {
		t.Errorf("stale uninstalled link: %v, want a stale warning", got[0])
	}
	// A path inside the root is a configuration error with an actionable fix.
	inside := filepath.Join(p.Root, "opt", "jdk")
	if got := LinksCheck(p, st, map[string]string{"jdk-21": inside}); got[0].Severity != Fail || !strings.Contains(got[0].Detail, "inside bunny's root") {
		t.Errorf("inside-root link: %v, want a failure", got[0])
	}
	// A wrong target for an installed package is reported, not accepted.
	other := filepath.Join(t.TempDir(), "other")
	if err := os.Symlink(p.InstallDir("jdk-21", "cli"), other); err != nil {
		t.Fatal(err)
	}
	if got := LinksCheck(p, st, map[string]string{"jdk-21": other}); got[0].Severity != Warn || !strings.Contains(got[0].Detail, "expected") {
		t.Errorf("wrong-target link: %v, want a warning", got[0])
	}
	// Foreign and missing entries must both be reported.
	both := map[string]string{"jdk-21": filepath.Join(dir, "missing"), "node-22": link}
	if got := LinksCheck(p, st, both); got[0].Severity != Fail || !strings.Contains(got[0].Detail, "jdk-21") {
		t.Errorf("foreign plus missing: %v, want a failure naming both", got[0])
	}
}

// os.Executable resolves symlinks; a root reached through one (/home ->
// /var/home) is still the active root.
func TestStrayBinaryCheckThroughSymlinkedRootIsOK(t *testing.T) {
	realRoot := t.TempDir()
	real := paths.At(realRoot)
	for _, dir := range []string{real.Bin(), real.State()} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(real.StateFile(), []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(t.TempDir(), "root")
	if err := os.Symlink(realRoot, linked); err != nil {
		t.Fatal(err)
	}
	withExecutable(t, real.BunnyBinary())
	if r := strayBinaryCheck(paths.At(linked)); r.Severity != OK {
		t.Errorf("the active root reached through a symlink must not warn, got %+v", r)
	}
}
