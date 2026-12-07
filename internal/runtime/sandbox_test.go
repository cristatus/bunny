package runtime

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cristatus/bunny/internal/config"
	"github.com/cristatus/bunny/internal/manifest"
	"github.com/cristatus/bunny/internal/ui"
)

// plainPrinter renders the reports without escape sequences, so assertions
// match on the text alone.
func plainPrinter() *ui.Printer { return ui.NewWithColor(io.Discard, false) }

// Policy resolves for a package with no config entry at all — that is what
// `bunny run --sandbox-profile <name> <id>` relies on — without that
// resolution implying the sandbox applies to ordinary launches.
func TestPolicyResolvesForUnconfiguredPackageWithoutActivatingIt(t *testing.T) {
	cfg := &config.Config{}
	got, err := ResolvePackageSandbox(cfg, "vscode", config.SandboxProfileDesktop)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Home != "isolated" {
		t.Fatalf("--sandbox-profile did not resolve the built-in: %+v", got)
	}
	if sandboxActivated(cfg, "vscode") {
		t.Fatal("resolving a policy must not activate normal launches")
	}
}

// Presence under sandbox.packages is the whole activation rule: there is no
// activation field, so a package that should stay direct is simply absent.
func TestSandboxActivationIsPackageMapPresence(t *testing.T) {
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"present":      {},
		"with-profile": {Profile: config.SandboxProfileDesktop},
	}}}
	if !sandboxActivated(cfg, "present") || !sandboxActivated(cfg, "with-profile") {
		t.Error("a present package entry activates normal launches")
	}
	if sandboxActivated(cfg, "absent") {
		t.Error("an absent package must not affect normal launches")
	}
	if sandboxActivated(nil, "present") {
		t.Error("no config means no activation")
	}
}

func TestPackageSelectsBuiltinProfileAndOverridesIt(t *testing.T) {
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"codex": {
			Profile: config.SandboxProfileAgent,
			SandboxPolicy: config.SandboxPolicy{
				Features: map[string]bool{"audio": true},
			},
		},
	}}}
	got, err := ResolvePackageSandbox(cfg, "codex", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Net.Mode != "host" || got.feature("x11") || !got.feature("audio") {
		t.Errorf("built-in profile or inline override not applied: %+v", got)
	}
}

// The agent profile is the only hardened built-in, and the only one that
// grants the working directory. Both have to survive profile resolution, or
// the profile silently degrades into a plain isolated launch.
func TestAgentProfileIsHardenedWithWritableCwd(t *testing.T) {
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"claude": {Profile: config.SandboxProfileAgent},
	}}}
	got, err := ResolvePackageSandbox(cfg, "claude", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Boundary != "hardened" {
		t.Errorf("agent profile must be hardened, got %q", got.Boundary)
	}
	if got.FS.Cwd != "write" {
		t.Errorf("agent profile must grant the working directory, got cwd %q", got.FS.Cwd)
	}
	if got.Net.Mode != "host" {
		t.Errorf("agent profile needs the network for the model API, got %q", got.Net.Mode)
	}
	if got.feature("agents") {
		t.Error("agent profile must not expose credential agents")
	}
	// The boundary mandates a new session and PID namespace, so tty is forced
	// off and the profile says so rather than asking for something it cannot
	// have. An interactive TUI still renders over inherited stdio.
	if got.feature("tty") {
		t.Error("hardened boundary forces tty off; the agent profile must not claim otherwise")
	}
	if got.Home != "isolated" {
		t.Errorf("agent config must persist across runs, got home %q", got.Home)
	}
}

func TestBuiltinProfilesSetAgentsAndTTY(t *testing.T) {
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"tool": {Profile: config.SandboxProfileOffline},
	}}}
	got, err := ResolvePackageSandbox(cfg, "tool", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.feature("agents") {
		t.Error("offline must disable credential agents")
	}
	if !got.feature("tty") {
		t.Error("offline must keep the controlling terminal")
	}
	// Asserted on the *resolved* policy, not just the profile definition:
	// offline expressed network through features.network until that alias
	// was removed, and a stale feature key would leave it silently online.
	if got.Net.Mode != "none" {
		t.Errorf("offline must isolate the network, got mode %q", got.Net.Mode)
	}
	for _, profile := range []string{
		config.SandboxProfileDesktop, config.SandboxProfileEphemeral, config.SandboxProfileClean,
	} {
		cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
			"tool": {Profile: profile},
		}}}
		got, err := ResolvePackageSandbox(cfg, "tool", "")
		if err != nil {
			t.Fatal(err)
		}
		if !got.feature("agents") || !got.feature("tty") {
			t.Errorf("profile %s should keep agents and tty enabled: %+v", profile, got.Features)
		}
	}
}

// The two remaining layers compose as documented: the profile supplies the
// base, the package's inline override wins per key for home/features, and
// hide accumulates across both rather than replacing.
func TestResolvePackageSandboxLayersProfileThenInlineOverride(t *testing.T) {
	cfg := &config.Config{Sandbox: config.Sandbox{
		Profiles: map[string]config.SandboxPolicy{
			"strict": {
				Home:     "shared",
				Hide:     []string{"~/profile-secret"},
				Features: map[string]bool{"audio": false, "wayland": false},
				Net:      &manifest.SandboxNet{Mode: "none"},
			},
		},
		Packages: map[string]config.SandboxPackage{
			"vscode": {
				Profile: "strict",
				SandboxPolicy: config.SandboxPolicy{
					Home:     "isolated",
					Hide:     []string{"~/package-secret"},
					Features: map[string]bool{"audio": true},
				},
			},
		},
	}}
	got, err := ResolvePackageSandbox(cfg, "vscode", "")
	if err != nil {
		t.Fatal(err)
	}
	// Inline override wins over the profile for a key both set.
	if got.Home != "isolated" {
		t.Errorf("Home = %q, want inline override isolated", got.Home)
	}
	if !got.Features["audio"] {
		t.Errorf("inline features override not applied: %v", got.Features)
	}
	// A key only the profile set survives.
	if got.Features["wayland"] {
		t.Errorf("profile-only feature lost: %v", got.Features)
	}
	if got.Net.Mode != "none" {
		t.Errorf("profile net.mode lost: %q", got.Net.Mode)
	}
	// hide accumulates across layers instead of replacing.
	for _, want := range []string{"~/profile-secret", "~/package-secret"} {
		if !slices.Contains(got.Hide, want) {
			t.Errorf("Hide = %v, missing %q", got.Hide, want)
		}
	}
}

func TestResolvePackageSandboxUnknownProfileFails(t *testing.T) {
	cfg := &config.Config{Sandbox: config.Sandbox{
		Packages: map[string]config.SandboxPackage{"vscode": {Profile: "missing"}},
	}}
	if _, err := ResolvePackageSandbox(cfg, "vscode", ""); err == nil {
		t.Fatal("expected an unknown configured profile to fail")
	}
	if _, err := ResolvePackageSandbox(&config.Config{}, "vscode", "missing"); err == nil {
		t.Fatal("expected an unknown --sandbox-profile to fail")
	}
}

func TestFinalizeRejectsPersistWithoutEphemeralHome(t *testing.T) {
	p := &PackageSandbox{Home: "isolated", Features: map[string]bool{}, Persist: []string{".claude/memory"}}
	if err := p.finalize("tool"); err == nil {
		t.Fatal("persist without home: ephemeral must be rejected")
	}
}

func TestFinalizeRejectsPathBothHiddenAndPersisted(t *testing.T) {
	p := &PackageSandbox{
		Home: "ephemeral", Features: map[string]bool{},
		Hide: []string{".claude/memory"}, Persist: []string{".claude/memory"},
	}
	if err := p.finalize("tool"); err == nil {
		t.Fatal("a path in both hide and persist must be rejected")
	}
}

// hide and persist can each be set in a different policy layer (a package
// override hiding what a profile persists, say); the merged-layer check in
// finalize must catch the conflict even when the two layers spelled the same
// path differently, unlike the same-layer check in manifest validation which
// only ever sees one literal spelling per layer.
func TestFinalizeRejectsPathBothHiddenAndPersistedAcrossLexicalForms(t *testing.T) {
	p := &PackageSandbox{
		Home: "ephemeral", Features: map[string]bool{},
		Hide: []string{"bar"}, Persist: []string{"foo/../bar"},
	}
	if err := p.finalize("tool"); err == nil {
		t.Fatal("equivalent hide/persist paths in different lexical forms must be rejected")
	}
}

func TestResolvePackageSandboxProfileOverride(t *testing.T) {
	cfg := &config.Config{Sandbox: config.Sandbox{
		Profiles: map[string]config.SandboxPolicy{
			"claude-persist": {Home: "isolated"},
			"claude-scratch": {Home: "ephemeral", Persist: []string{".claude/memory"}},
		},
		Packages: map[string]config.SandboxPackage{
			"claude": {Profile: "claude-persist"},
		},
	}}
	got, err := ResolvePackageSandbox(cfg, "claude", "claude-scratch")
	if err != nil {
		t.Fatal(err)
	}
	if got.Home != "ephemeral" || !slices.Equal(got.Persist, []string{".claude/memory"}) {
		t.Errorf("--sandbox-profile override did not take effect: %+v", got)
	}
	// Without an override the package's configured profile still applies.
	got, err = ResolvePackageSandbox(cfg, "claude", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Home != "isolated" {
		t.Errorf("configured profile should apply without an override: %+v", got)
	}
}

// bunny run --sandbox-profile ephemeral <id> must work ad hoc on a package
// with no sandbox.packages entry at all: the built-in profile is available
// without any config, and a profileOverride forces it regardless of
// activation.
func TestResolvePackageSandboxEphemeralProfileOnUnconfiguredPackage(t *testing.T) {
	got, err := ResolvePackageSandbox(&config.Config{}, "gh", config.SandboxProfileEphemeral)
	if err != nil {
		t.Fatal(err)
	}
	if got.Home != "ephemeral" || len(got.Persist) != 0 {
		t.Errorf("built-in ephemeral profile did not apply: %+v", got)
	}
	if got.Net.Mode != "host" || !got.feature("x11") {
		t.Errorf("built-in ephemeral profile should stay as permissive as desktop: %+v", got)
	}
}

func TestResolvePackageSandboxUnknownProfileOverride(t *testing.T) {
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{"claude": {}}}}
	if _, err := ResolvePackageSandbox(cfg, "claude", "does-not-exist"); err == nil {
		t.Fatal("expected an unknown --sandbox-profile override to fail")
	}
}

func TestSandboxArgsEphemeralHomeOverlaysAndPersists(t *testing.T) {
	root := t.TempDir()
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "claude"},
		BinPath:  "/opt/claude/claude",
		Vars:     map[string]string{"data": root},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	home := filepath.Join(root, "home")
	persistPath := filepath.Join(home, ".claude", "memory")
	// A persist entry must already exist in the seed, as if a prior
	// persistent (home: isolated) launch had established it.
	if err := mkdir(persistPath); err != nil {
		t.Fatal(err)
	}
	policy := finalized(t, &PackageSandbox{Home: "ephemeral", Persist: []string{".claude/memory"}})
	plan, err := buildSandboxPlan(p, policy, "/work", t.TempDir(), sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	args := pinnedArgs(t, plan)
	if indexSequence(args, []string{"--overlay-src", home, "--tmp-overlay", home}) < 0 {
		t.Errorf("ephemeral home missing overlay mount: %v", args)
	}
	if indexSequence(args, []string{"--bind", persistPath, persistPath}) < 0 {
		t.Errorf("persist path missing bind-through: %v", args)
	}
	if v, _ := setenvValue(args, "HOME"); v != home {
		t.Errorf("HOME = %q, want %q", v, home)
	}
}

// A persist entry that does not yet exist must fail closed, exactly like a
// missing hide path, rather than have Bunny guess a type and create it —
// which would also mean a read-only --explain mutates the host.
func TestPersistPathMustAlreadyExist(t *testing.T) {
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "claude"},
		BinPath:  "/opt/claude/claude",
		Vars:     map[string]string{"data": t.TempDir()},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	policy := finalized(t, &PackageSandbox{Home: "ephemeral", Persist: []string{".claude/memory"}})
	_, err := sandboxArgs(p, policy, "/work", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing persist path must fail closed, got %v", err)
	}
	home := filepath.Join(p.Vars["data"], "home")
	if _, statErr := os.Stat(filepath.Join(home, ".claude")); !os.IsNotExist(statErr) {
		t.Errorf("planning must not create the persist path on failure: %v", statErr)
	}
}

// A persist entry may be an existing regular file (a "memory file"), not
// just a directory; Bunny must preserve whatever type is already there.
func TestPersistPathPreservesExistingFileType(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	memory := filepath.Join(home, ".claude", "memory.md")
	if err := mkdir(filepath.Dir(memory)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(memory, []byte("notes"), 0644); err != nil {
		t.Fatal(err)
	}
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "claude"},
		BinPath:  "/opt/claude/claude",
		Vars:     map[string]string{"data": root},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	policy := finalized(t, &PackageSandbox{Home: "ephemeral", Persist: []string{".claude/memory.md"}})
	plan, err := buildSandboxPlan(p, policy, "/work", t.TempDir(), sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	args := pinnedArgs(t, plan)
	if indexSequence(args, []string{"--bind", memory, memory}) < 0 {
		t.Errorf("persisted file missing bind-through: %v", args)
	}
	if info, err := os.Stat(memory); err != nil || info.IsDir() {
		t.Errorf("persist must not turn an existing file into a directory: %v", err)
	}
}

// A persist entry that resolves outside the home through a symlink must be
// refused: a package run with an isolated home could plant such a symlink
// during an earlier run, and an ephemeral run must not follow it back out to
// an arbitrary host path.
func TestPersistPathSymlinkEscapeRefused(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	if err := mkdir(filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(home, ".claude", "memory")); err != nil {
		t.Fatal(err)
	}
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "claude"},
		BinPath:  "/opt/claude/claude",
		Vars:     map[string]string{"data": root},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	policy := finalized(t, &PackageSandbox{Home: "ephemeral", Persist: []string{".claude/memory"}})
	if _, err := sandboxArgs(p, policy, "/work", t.TempDir()); err == nil {
		t.Fatal("persist path escaping home through a symlink must be refused")
	}
}

// home: clean needs no pre-existing seed at all — unlike ephemeral, it is a
// bare tmpfs with no lower layer — so this deliberately does not create
// anything under {data}/home first.
func TestSandboxArgsCleanHomeReplacesHomeWithTmpfs(t *testing.T) {
	root := t.TempDir()
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "claude"},
		BinPath:  "/opt/claude/claude",
		Vars:     map[string]string{"data": root},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	home := filepath.Join(root, "home")
	policy := finalized(t, &PackageSandbox{Home: "clean"})
	args, err := sandboxArgs(p, policy, "/work", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if indexSequence(args, []string{"--tmpfs", home}) < 0 {
		t.Errorf("clean home missing tmpfs mount: %v", args)
	}
	if v, _ := setenvValue(args, "HOME"); v != home {
		t.Errorf("HOME = %q, want %q", v, home)
	}
}

// A persist entry has nothing to punch a hole back to under home: clean —
// there is no seed — so it must be rejected the same way it is for isolated
// and shared, not silently ignored.
func TestFinalizeRejectsPersistWithCleanHome(t *testing.T) {
	p := &PackageSandbox{Home: "clean", Features: map[string]bool{}, Persist: []string{".claude/memory"}}
	if err := p.finalize("tool"); err == nil {
		t.Fatal("persist with home: clean must be rejected")
	}
}

func TestExplainSandboxReportsEphemeralHomeAndPersist(t *testing.T) {
	root := t.TempDir()
	// Seed the persist path as a prior persistent launch would; --explain
	// must not be the thing that creates it (see TestExplainSandboxIsReadOnly).
	if err := mkdir(filepath.Join(root, "home", ".claude", "memory")); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"claude": {SandboxPolicy: config.SandboxPolicy{Home: "ephemeral", Persist: []string{".claude/memory"}}},
	}}}
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "claude"},
		BinPath:  "/opt/claude/claude",
		Vars:     map[string]string{"data": root},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	// A returned error here can legitimately be this host's readiness section
	// (e.g. no bwrap installed) rather than a policy problem — go test ./...
	// must not depend on real sandbox tooling — so the assertions below check
	// the rendered content, not err.
	out, err := ExplainSandbox(p, cfg, "", plainPrinter())
	if err != nil {
		t.Logf("host readiness (environment-dependent, not under test): %v", err)
	}
	if !strings.Contains(out, "ephemeral") {
		t.Errorf("--explain must report the ephemeral home mode: %s", out)
	}
	if !strings.Contains(out, "persist") || !strings.Contains(out, ".claude/memory") {
		t.Errorf("--explain must report the persist paths: %s", out)
	}
	for _, want := range []string{"Risk summary", "host home", "package home", "credentials", "Enforcement"} {
		if !strings.Contains(out, want) {
			t.Errorf("--explain risk summary missing %q:\n%s", want, out)
		}
	}
}

// --explain must never touch the host: it plans and formats only. A prior
// bug had planning auto-create persist directories, which fired even for
// --explain since it shares the same planPackageSandbox call as a real
// launch.
func TestExplainSandboxIsReadOnly(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"claude": {SandboxPolicy: config.SandboxPolicy{Home: "ephemeral", Persist: []string{".claude/memory"}}},
	}}}
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "claude"},
		BinPath:  "/opt/claude/claude",
		Vars:     map[string]string{"data": root},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	// The persist path does not exist yet, so explain resolves policy and
	// reports the ephemeral home fine, but planning the persist bind fails —
	// and either way must not have created anything under {data}.
	if _, err := ExplainSandbox(p, cfg, "", plainPrinter()); err == nil {
		t.Fatal("expected --explain to surface the missing persist path as an error")
	}
	if _, statErr := os.Stat(home); !os.IsNotExist(statErr) {
		t.Errorf("--explain must not create the isolated/ephemeral home on disk: %v", statErr)
	}
}

// Explain must report a plain `bunny run` accurately: a package with no
// forced sandbox and no configured "always" activation runs directly, so it
// must say that rather than the plan a forced launch would produce.
func TestExplainReportsDirectRunWhenNotSandboxed(t *testing.T) {
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "node-22"},
		BinPath:  "/opt/node/bin/node",
		Vars:     map[string]string{"data": t.TempDir()},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	out, err := Explain(p, &config.Config{}, ActivationDefault, "", plainPrinter())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "runs directly") {
		t.Errorf("expected a direct-run report, got: %s", out)
	}
}

// --sandbox forces the full plan even for a package with no configured
// activation, matching ExecPackageSandboxed.
func TestExplainReportsSandboxPlanWhenForced(t *testing.T) {
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "node-22"},
		BinPath:  "/opt/node/bin/node",
		Vars:     map[string]string{"data": t.TempDir()},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	// See the comment in TestExplainSandboxReportsEphemeralHomeAndPersist: a
	// returned error may just be this host's readiness section, not a policy
	// problem.
	out, err := Explain(p, &config.Config{}, ActivationForced, "", plainPrinter())
	if err != nil {
		t.Logf("host readiness (environment-dependent, not under test): %v", err)
	}
	if strings.Contains(out, "runs directly") {
		t.Errorf("--sandbox must force the full plan, got: %s", out)
	}
	if !strings.Contains(out, "boundary") {
		t.Errorf("expected the full sandbox report, got: %s", out)
	}
}

// A package configured for "always" activation is already sandboxed on a
// plain `bunny run`; Explain must report that plan without needing --sandbox.
func TestExplainReportsSandboxPlanWhenAlwaysActivated(t *testing.T) {
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "claude"},
		BinPath:  "/opt/claude/claude",
		Vars:     map[string]string{"data": t.TempDir()},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{"claude": {}}}}
	// See the comment in TestExplainSandboxReportsEphemeralHomeAndPersist: a
	// returned error may just be this host's readiness section, not a policy
	// problem.
	out, err := Explain(p, cfg, ActivationDefault, "", plainPrinter())
	if err != nil {
		t.Logf("host readiness (environment-dependent, not under test): %v", err)
	}
	if strings.Contains(out, "runs directly") {
		t.Errorf("always-activated package must report the full plan, got: %s", out)
	}
}

// --no-sandbox has to report itself honestly in both directions: it skipped
// a real policy, or the package had none and the flag changed nothing. A
// reader debugging a launch needs to know which of the two happened.
func TestExplainReportsTheBypass(t *testing.T) {
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "code"},
		BinPath:  "/opt/vscode/code",
		Vars:     map[string]string{"data": t.TempDir()},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	armed := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{"code": {}}}}
	out, err := Explain(p, armed, ActivationBypassed, "", plainPrinter())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "runs directly") || !strings.Contains(out, "skips its configured policy") {
		t.Errorf("a bypassed policy must be reported as skipped: %s", out)
	}

	out, err = Explain(p, &config.Config{}, ActivationBypassed, "", plainPrinter())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "changes nothing") {
		t.Errorf("a bypass with no policy to skip must say so: %s", out)
	}
}

func TestSandboxArgsIsolatesHomeAndDisablesFeatures(t *testing.T) {
	root := t.TempDir()
	hostHome := t.TempDir()
	secret := filepath.Join(hostHome, ".ssh")
	if err := mkdir(secret); err != nil {
		t.Fatal(err)
	}
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "vscode"},
		BinPath:  "/opt/vscode/code",
		CmdArgs:  []string{"--version"},
		Vars:     map[string]string{"data": root},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir(), "DISPLAY=:0", "WAYLAND_DISPLAY=wayland-0"},
	}
	policy := finalized(t, &PackageSandbox{
		Home: "isolated",
		Hide: []string{"~/.ssh"},
		Net:  NetPolicy{Mode: "none"},
		Features: map[string]bool{
			"x11": false, "wayland": false,
			"dbus": false, "audio": false,
		},
	})
	args, err := sandboxArgs(p, policy, "/work", hostHome)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]string{
		{"--dev-bind", "/", "/"},
		{"--unshare-net"},
		{"--clearenv"},
		{"--setenv", "HOME", filepath.Join(root, "home")},
		{"--tmpfs", secret},
		{"--chdir", "/work", "--", "/opt/vscode/code", "--version"},
	} {
		if indexSequence(args, want) < 0 {
			t.Errorf("args missing %v: %v", want, args)
		}
	}
	// Disabled-feature variables are dropped from the payload env, not
	// re-set: --clearenv means their absence is the removal.
	for _, name := range []string{"DISPLAY", "WAYLAND_DISPLAY"} {
		if _, ok := setenvValue(args, name); ok {
			t.Errorf("disabled feature variable %q must not be set for the payload: %v", name, args)
		}
	}
}

func TestSandboxArgsSharedHomeAndDefaultFeatures(t *testing.T) {
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "vscode"},
		BinPath:  "/opt/vscode/code",
		Vars:     map[string]string{"data": t.TempDir()},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	args, err := sandboxArgs(p, finalized(t, &PackageSandbox{Home: "shared"}), "/work", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(args, "--unshare-net") || slices.Contains(args, "--tmpfs") ||
		indexSequence(args, []string{"--setenv", "HOME"}) >= 0 ||
		indexSequence(args, []string{"--unsetenv", "DISPLAY"}) >= 0 ||
		slices.Contains(args, "--new-session") {
		t.Fatalf("shared home with default features should retain native integration: %v", args)
	}
}

func TestDisabledFeaturesMaskDocumentedEndpoints(t *testing.T) {
	runtimeDir := t.TempDir()
	hostHome := t.TempDir()
	busSocket := filepath.Join(runtimeDir, "bus")
	waylandSocket := filepath.Join(runtimeDir, "wayland-0")
	waylandLock := filepath.Join(runtimeDir, "wayland-0.lock")
	pulseDir := filepath.Join(runtimeDir, "pulse")
	pipewireSocket := filepath.Join(runtimeDir, "pipewire-0")
	gnupgDir := filepath.Join(runtimeDir, "gnupg")
	keyringDir := filepath.Join(runtimeDir, "keyring")
	sshSocket := filepath.Join(runtimeDir, "gcr-ssh")
	xauthority := filepath.Join(hostHome, ".Xauthority")
	for _, dir := range []string{pulseDir, gnupgDir, keyringDir} {
		if err := mkdir(dir); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{busSocket, waylandSocket, waylandLock, pipewireSocket, xauthority} {
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	listenUnix(t, sshSocket)

	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "tool"},
		BinPath:  "/opt/tool/tool",
		Vars:     map[string]string{"data": t.TempDir()},
		Env:      []string{"XDG_RUNTIME_DIR=" + runtimeDir, "SSH_AUTH_SOCK=" + sshSocket},
	}
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	policy := finalized(t, &PackageSandbox{Home: "isolated", Features: map[string]bool{
		"x11": false, "wayland": false, "dbus": false, "audio": false, "agents": false,
	}})
	args, err := sandboxArgs(p, policy, "/work", hostHome)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]string{
		{"--ro-bind", "/dev/null", busSocket},
		{"--ro-bind", "/dev/null", waylandSocket},
		{"--ro-bind", "/dev/null", waylandLock},
		{"--tmpfs", pulseDir},
		{"--ro-bind", "/dev/null", pipewireSocket},
		{"--tmpfs", gnupgDir},
		{"--tmpfs", keyringDir},
		{"--ro-bind", "/dev/null", sshSocket},
		{"--ro-bind", "/dev/null", xauthority},
	} {
		if indexSequence(args, want) < 0 {
			t.Errorf("args missing %v: %v", want, args)
		}
	}
	// SSH_AUTH_SOCK is a real value here; disabling agents must keep it out
	// of the payload env, which --clearenv does by simply not re-setting it.
	if _, ok := setenvValue(args, "SSH_AUTH_SOCK"); ok {
		t.Errorf("agents: false must not set SSH_AUTH_SOCK for the payload: %v", args)
	}
}

func TestNetworkFalseForcesDBusMasksWithoutUnsettingItsVariable(t *testing.T) {
	runtimeDir := t.TempDir()
	busSocket := filepath.Join(runtimeDir, "bus")
	if err := os.WriteFile(busSocket, nil, 0600); err != nil {
		t.Fatal(err)
	}
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "tool"},
		BinPath:  "/opt/tool/tool",
		Vars:     map[string]string{"data": t.TempDir()},
		Env:      []string{"XDG_RUNTIME_DIR=" + runtimeDir},
	}
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	p.Env = append(p.Env, "DBUS_SESSION_BUS_ADDRESS=unix:path="+busSocket)
	policy := finalized(t, &PackageSandbox{
		Home: "isolated", Net: NetPolicy{Mode: "none"},
		Features: map[string]bool{"dbus": true},
	})
	args, err := sandboxArgs(p, policy, "/work", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if indexSequence(args, []string{"--ro-bind", "/dev/null", busSocket}) < 0 {
		t.Errorf("network isolation did not force the user bus mask: %v", args)
	}
	// The masks are the enforcement; a scoped policy that left dbus enabled
	// keeps the address variable for the payload rather than misreporting.
	if v, ok := setenvValue(args, "DBUS_SESSION_BUS_ADDRESS"); !ok || v != "unix:path="+busSocket {
		t.Errorf("dbus left enabled must keep its variable for the payload: %v", args)
	}
}

func TestMissingHidePathFailsClosed(t *testing.T) {
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "tool"},
		BinPath:  "/opt/tool/tool",
		Vars:     map[string]string{"data": t.TempDir()},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	policy := finalized(t, &PackageSandbox{Home: "isolated", Hide: []string{"~/.does-not-exist"}})
	_, err := sandboxArgs(p, policy, "/work", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing hide path must fail closed, got %v", err)
	}
}

func TestTTYFalseAddsProcessIsolation(t *testing.T) {
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "tool"},
		BinPath:  "/opt/tool/tool",
		Vars:     map[string]string{"data": t.TempDir()},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	args, err := sandboxArgs(p, finalized(t, &PackageSandbox{Home: "isolated", Features: map[string]bool{"tty": false}}), "/work", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]string{{"--new-session"}, {"--unshare-pid"}, {"--proc", "/proc"}} {
		if indexSequence(args, want) < 0 {
			t.Errorf("tty: false missing %v: %v", want, args)
		}
	}
}

func TestConfigFileBoundReadOnlyOnlyWhenPresent(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "bunny")
	p := &Prepared{
		Manifest:   &manifest.Manifest{ID: "tool"},
		BinPath:    "/opt/tool/tool",
		Vars:       map[string]string{"data": t.TempDir()},
		Env:        []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
		ConfigFile: filepath.Join(configDir, "config.yaml"),
	}
	policy := finalized(t, &PackageSandbox{Home: "isolated"})

	args, err := sandboxArgs(p, policy, "/work", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if indexSequence(args, []string{"--ro-bind", configDir, configDir}) >= 0 {
		t.Errorf("an absent optional config directory must not be bound or created: %v", args)
	}
	if _, err := os.Stat(configDir); !os.IsNotExist(err) {
		t.Errorf("the scoped planner must not create the config directory: %v", err)
	}

	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatal(err)
	}
	args, err = sandboxArgs(p, policy, "/work", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if indexSequence(args, []string{"--ro-bind", configDir, configDir}) < 0 {
		t.Errorf("an existing config directory must be bound read-only: %v", args)
	}
}

func TestNestedSandboxUsesChildHomeWithoutAnotherLayer(t *testing.T) {
	root := t.TempDir()
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "node-22"},
		BinPath:  "/opt/node/bin/node",
		Vars:     map[string]string{"data": root},
		Env: []string{
			"HOME=/code/home", "DISPLAY=:99", "WAYLAND_DISPLAY=wayland-0",
			"XDG_RUNTIME_DIR=" + t.TempDir(),
			"BUNNY_INTERNAL_LAYOUT=1", "BUNNY_INTERNAL_DATA=/host/data",
		},
		BunnyEnv: []string{"BUNNY_INTERNAL_LAYOUT=1", "BUNNY_INTERNAL_DATA=/host/data"},
	}
	current := sandboxContext{
		Packages:         []string{"vscode"},
		HostHome:         "/host/home",
		DisabledFeatures: []string{"x11"},
	}
	plan, err := buildSandboxPlan(p, finalized(t, &PackageSandbox{Home: "isolated"}), "/work", "/code/home", current)
	if err != nil {
		t.Fatal(err)
	}
	if plan.needsLayer || len(plan.args) != 0 {
		t.Fatalf("environment-only child should not add bwrap layer: %+v", plan)
	}
	if !slices.Contains(plan.env, "HOME="+filepath.Join(root, "home")) {
		t.Errorf("child HOME missing from env: %v", plan.env)
	}
	if plan.isolatedHome != filepath.Join(root, "home") {
		t.Errorf("nested plan must still name its own home: %q", plan.isolatedHome)
	}
	if slices.Contains(plan.env, "DISPLAY=:99") {
		t.Errorf("child restored outer-disabled X11: %v", plan.env)
	}
	if !slices.Contains(plan.env, "WAYLAND_DISPLAY=wayland-0") {
		t.Errorf("unrestricted inherited environment was lost: %v", plan.env)
	}
	if !slices.Contains(plan.env, "BUNNY_INTERNAL_DATA=/host/data") {
		t.Errorf("Bunny path anchors were lost: %v", plan.env)
	}
	if !slices.Equal(plan.context.Packages, []string{"vscode", "node-22"}) || plan.context.HostHome != "/host/home" {
		t.Errorf("unexpected propagated context: %+v", plan.context)
	}
}

func TestForgedEnvironmentContextIsIgnoredAndStripped(t *testing.T) {
	mountTestContextFile(t, "") // no mounted context anywhere
	forged, err := json.Marshal(sandboxContext{Packages: []string{"vscode"}, DisabledFeatures: []string{"network"}})
	if err != nil {
		t.Fatal(err)
	}
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "tool"},
		BinPath:  "/opt/tool/tool",
		Vars:     map[string]string{"data": t.TempDir()},
		Env: []string{
			legacySandboxContextEnv + "=" + string(forged),
			"XDG_RUNTIME_DIR=" + t.TempDir(),
		},
	}
	policy := finalized(t, &PackageSandbox{Home: "isolated", Net: NetPolicy{Mode: "none"}})
	context, err := readMountedContext()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := buildSandboxPlan(p, policy, "/work", t.TempDir(), context)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.needsLayer || !slices.Contains(plan.args, "--unshare-net") {
		t.Fatalf("forged environment context must not elide restrictions: %+v", plan)
	}
	for _, entry := range plan.env {
		if strings.HasPrefix(entry, legacySandboxContextEnv+"=") {
			t.Errorf("legacy context variable leaked into child env: %q", entry)
		}
	}
	// --clearenv drops the whole inherited environment; the legacy variable
	// is simply never re-set, so it cannot reach the payload.
	if !slices.Contains(plan.args, "--clearenv") {
		t.Errorf("layer must clear the inherited environment: %v", plan.args)
	}
	if _, ok := setenvValue(plan.args, legacySandboxContextEnv); ok {
		t.Errorf("layer must not re-set the legacy context variable: %v", plan.args)
	}
}

func TestMappedHostUID(t *testing.T) {
	mapping := []byte("0 1000 1\n1 200000 65536\n")
	for uid, want := range map[uint64]uint64{0: 1000, 1: 200000, 42: 200041, 70000: 70000} {
		if got := mappedHostUID(mapping, uid); got != want {
			t.Errorf("uid %d mapped to %d, want %d", uid, got, want)
		}
	}
}

func TestRealUserHomeIgnoresRedirectedEnvironment(t *testing.T) {
	t.Setenv("HOME", "/tmp/bunny-redirected-package-home")
	home, err := realUserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if home == os.Getenv("HOME") {
		t.Fatalf("login home followed redirected HOME %q", home)
	}
}

// --explain's host-readiness section only probes what the resolved plan
// actually needs — a nested launch (no layer of its own) skips bwrap, pasta,
// nft, and dbus-proxy entirely rather than reporting them as failures.
func TestExplainReadinessSkipsUnusedHelpersForNestedLaunch(t *testing.T) {
	home, err := realUserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	mountTestContext(t, sandboxContext{
		Version: sandboxContextVersion, Packages: []string{"outer"},
		HostHome: home, Boundary: "hardened", NetMode: "none",
		DisabledFeatures: []string{"agents", "dbus"},
	})
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "tool"}, BinPath: "/opt/tool/tool",
		Vars: map[string]string{"data": t.TempDir()}, Env: []string{"HOME=/parent/home"},
	}
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"tool": {SandboxPolicy: config.SandboxPolicy{Home: "shared"}},
	}}}
	out, err := ExplainSandbox(p, cfg, "", plainPrinter())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Host readiness", "· bwrap", "ready to launch"} {
		if !strings.Contains(out, want) {
			t.Errorf("explain missing %q:\n%s", want, out)
		}
	}
}

func TestMalformedMountedContextFailsLaunch(t *testing.T) {
	path := mountTestContextFile(t, "{not json")
	if _, err := readSandboxContextFile(path); err == nil {
		t.Fatal("malformed mounted context must be a launch error")
	}
	if _, err := inheritSandboxEnv(nil); err == nil {
		t.Fatal("direct launch must fail on a malformed mounted context")
	}
}

func TestMountedContextRoundTrip(t *testing.T) {
	want := sandboxContext{
		Packages:         []string{"vscode"},
		HostHome:         "/host/home",
		Hidden:           []string{"/host/home/.ssh"},
		DisabledFeatures: []string{"network", "x11"},
	}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	mountTestContextFile(t, string(data))
	got, err := readMountedContext()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Packages, want.Packages) || !slices.Equal(got.Hidden, want.Hidden) ||
		!slices.Equal(got.DisabledFeatures, want.DisabledFeatures) || got.HostHome != want.HostHome {
		t.Errorf("context round trip mismatch: %+v", got)
	}
}

func TestDirectChildCannotRestoreOuterDisabledEnvironment(t *testing.T) {
	context := sandboxContext{
		Packages:         []string{"vscode"},
		HostHome:         "/host/home",
		DisabledFeatures: []string{"x11", "audio"},
	}
	env := inheritedSandboxEnv([]string{
		"DISPLAY=:99", "PULSE_SERVER=restored", "WAYLAND_DISPLAY=wayland-0",
	}, context)
	if slices.Contains(env, "DISPLAY=:99") || slices.Contains(env, "PULSE_SERVER=restored") {
		t.Errorf("direct child restored an outer-disabled integration: %v", env)
	}
	if !slices.Contains(env, "WAYLAND_DISPLAY=wayland-0") {
		t.Errorf("direct child lost an allowed integration: %v", env)
	}
}

// finalized resolves a hand-built test policy the way ResolvePackageSandbox
// does, so plans see concrete modes and boundary-sensitive defaults.
func finalized(t *testing.T, p *PackageSandbox) *PackageSandbox {
	t.Helper()
	if p.Home == "" {
		p.Home = "isolated"
	}
	if p.Features == nil {
		p.Features = map[string]bool{}
	}
	if err := p.finalize("test"); err != nil {
		t.Fatal(err)
	}
	return p
}

// mountTestContextFile points the fixed context location at a scratch file
// holding content, or at a nonexistent path when content is empty. It stands
// in for the read-only file a real sandbox layer mounts.
func mountTestContextFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sandbox-context.json")
	if content != "" {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	old := sandboxContextFile
	sandboxContextFile = path
	t.Cleanup(func() { sandboxContextFile = old })
	return path
}

// mountTestContext installs an encoded context, as an enclosing layer would.
func mountTestContext(t *testing.T, context sandboxContext) {
	t.Helper()
	data, err := json.Marshal(context)
	if err != nil {
		t.Fatal(err)
	}
	mountTestContextFile(t, string(data))
}

func mkdir(path string) error { return os.MkdirAll(path, 0755) }

// setenvValue returns the value of a bwrap --setenv NAME VALUE triple.
func setenvValue(args []string, name string) (string, bool) {
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--setenv" && args[i+1] == name {
			return args[i+2], true
		}
	}
	return "", false
}

func indexSequence(values, sequence []string) int {
	for i := 0; i+len(sequence) <= len(values); i++ {
		if slices.Equal(values[i:i+len(sequence)], sequence) {
			return i
		}
	}
	return -1
}

// A policy that resolves but cannot be built here is exactly what --explain is
// for, so it reports what was asked rather than returning nothing. The error
// still travels, so a caller's exit status says the launch would fail.
func TestExplainBlockedPolicyStillReports(t *testing.T) {
	policy := &PackageSandbox{
		Profile:  "agent",
		Boundary: "hardened",
		Home:     "isolated",
		Net:      NetPolicy{Mode: "host"},
		FS:       FSPolicy{Cwd: "write"},
	}
	out := explainBlocked(policy, plainPrinter())
	for _, want := range []string{"profile", "agent", "hardened", "cwd write"} {
		if !strings.Contains(out, want) {
			t.Errorf("blocked explanation missing %q:\n%s", want, out)
		}
	}
	// Every row is what was requested, not what is in force — nothing here was
	// planned, so claiming enforcement would be a lie.
	if strings.Contains(out, "mount") {
		t.Errorf("a blocked policy must not report enforcement levels:\n%s", out)
	}
	// The caller prints the error; repeating it would say it twice.
	if strings.Contains(out, "protected root") {
		t.Errorf("the blocker belongs to the caller's error, not a row:\n%s", out)
	}
}

// An error about a value the user did not write says where it came from, so it
// points at something they can change.
func TestPolicySourceNamesTheProfile(t *testing.T) {
	if got := policySource(&PackageSandbox{Profile: "agent"}); !strings.Contains(got, "agent") {
		t.Errorf("got %q, want the profile named", got)
	}
	if got := policySource(&PackageSandbox{}); strings.Contains(got, "profile") {
		t.Errorf("an inline policy has no profile to name, got %q", got)
	}
}

// The wiring, not the renderer: ExplainSandbox must return the explanation
// alongside the error, or --explain tells a reader less than attempting the
// launch would. Planning is made to fail the way it does in practice — a
// hardened cwd: write launched from the host home.
func TestExplainSandboxReturnsOutputWithTheError(t *testing.T) {
	cwd, err := realUserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	oldCWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Skipf("cannot enter login home: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldCWD) })

	p, _ := hardenedPrepared(t)
	cfg := &config.Config{Sandbox: config.Sandbox{
		Profiles: map[string]config.SandboxPolicy{
			"locked": {Boundary: "hardened", FS: &manifest.SandboxFS{Cwd: "write"}},
		},
	}}
	out, err := ExplainSandbox(p, cfg, "locked", plainPrinter())
	if err == nil {
		t.Fatal("a hardened cwd: write at the home root must fail to plan")
	}
	if out == "" {
		t.Fatal("the explanation must accompany the error")
	}
	if !strings.Contains(out, "locked") {
		t.Errorf("the explanation must name the profile that asked:\n%s", out)
	}
	if !strings.Contains(err.Error(), "locked") {
		t.Errorf("the error must name the profile too: %v", err)
	}
}

// The filesystem boundary says nothing about the environment: a hardened
// package cannot read ~/.aws and, before this policy existed, was still
// handed AWS_SECRET_ACCESS_KEY, because the launch environment starts from
// the host's own.
func TestEnvPolicyDropsHiddenHostVariables(t *testing.T) {
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "claude"},
		BinPath:  "/opt/claude/claude",
		Vars:     map[string]string{"data": t.TempDir()},
		Env: []string{
			"XDG_RUNTIME_DIR=" + t.TempDir(),
			"AWS_SECRET_ACCESS_KEY=leak", "AWS_PROFILE=work",
			"GH_TOKEN=leak", "EDITOR=vi", "PATH=/usr/bin",
		},
	}
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"claude": {SandboxPolicy: config.SandboxPolicy{
			Boundary: "hardened",
			Net:      &manifest.SandboxNet{Mode: "host"},
			Env:      &manifest.SandboxEnv{Hide: []string{"AWS_*", "GH_TOKEN"}},
		}},
	}}}
	plan, _, err := planPackageSandbox(p, cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	env := envMap(plan.env)
	for _, gone := range []string{"AWS_SECRET_ACCESS_KEY", "AWS_PROFILE", "GH_TOKEN"} {
		if _, ok := env[gone]; ok {
			t.Errorf("%s must not cross the boundary: %v", gone, plan.env)
		}
	}
	for _, kept := range []string{"EDITOR", "PATH"} {
		if _, ok := env[kept]; !ok {
			t.Errorf("%s was not hidden and must still cross: %v", kept, plan.env)
		}
	}
}

// keep is deny-by-default for the host environment, matching what the
// hardened boundary does with the filesystem. What bunny set for the launch
// is not host state and is never filtered out from under the package —
// without that rule the package loses its own JAVA_HOME and its HOME.
func TestEnvPolicyKeepListAdmitsOnlyWhatItNames(t *testing.T) {
	kept := []string{"KEEPME"}
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "claude"},
		BinPath:  "/opt/claude/claude",
		Vars:     map[string]string{"data": t.TempDir()},
		Injected: []string{"JAVA_HOME"},
		Env: []string{
			"XDG_RUNTIME_DIR=" + t.TempDir(), "JAVA_HOME=/opt/jdk",
			"KEEPME=yes", "SECRET_TOKEN=leak", "PATH=/usr/bin",
		},
	}
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"claude": {SandboxPolicy: config.SandboxPolicy{Env: &manifest.SandboxEnv{Keep: &kept}}},
	}}}
	plan, _, err := planPackageSandbox(p, cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	env := envMap(plan.env)
	if _, ok := env["SECRET_TOKEN"]; ok {
		t.Errorf("an unlisted host variable must not cross: %v", plan.env)
	}
	for _, want := range []string{"KEEPME", "JAVA_HOME", "PATH", "HOME"} {
		if _, ok := env[want]; !ok {
			t.Errorf("%s must survive a keep list: %v", want, plan.env)
		}
	}
}

// A package that cannot exec a child looks broken rather than restricted, so
// PATH crosses every keep list — but hide names it explicitly, and an
// explicit name is a decision.
func TestEnvPolicyPathSurvivesKeepButNotAnExplicitHide(t *testing.T) {
	none := []string{}
	filter := newEnvFilter(EnvPolicy{Keep: none, KeepSet: true}, nil)
	values := map[string]string{"PATH": "/usr/bin", "OTHER": "x"}
	filter.apply(values)
	if _, ok := values["PATH"]; !ok || len(values) != 1 {
		t.Fatalf("keep must not drop PATH: %v", values)
	}

	explicit := newEnvFilter(EnvPolicy{Hide: []string{"PATH"}}, nil)
	values = map[string]string{"PATH": "/usr/bin"}
	explicit.apply(values)
	if _, ok := values["PATH"]; ok {
		t.Error("an exact hide names PATH on purpose and must be obeyed")
	}

	sweep := newEnvFilter(EnvPolicy{Hide: []string{"PA*"}}, nil)
	values = map[string]string{"PATH": "/usr/bin", "PAGER": "less"}
	sweep.apply(values)
	if _, ok := values["PATH"]; !ok {
		t.Error("a prefix sweep must not take PATH out from under a package")
	}
	if _, ok := values["PAGER"]; ok {
		t.Error("the sweep must still apply to everything else")
	}
}

// An absent policy is not an empty one: the payload inherits the host
// environment, which is what every launch did before the key existed.
func TestEnvPolicyAbsentPassesEverything(t *testing.T) {
	values := map[string]string{"AWS_SECRET_ACCESS_KEY": "x", "EDITOR": "vi"}
	newEnvFilter(EnvPolicy{}, nil).apply(values)
	if len(values) != 2 {
		t.Fatalf("no policy must change nothing: %v", values)
	}
}

// The abstract X11 socket lives in the network namespace, so no filesystem
// control reaches it while the host namespace is shared — verified against a
// real launch: a hardened package with x11 off and net: host connects to
// @/tmp/.X11-unix/X0, and the same package under net: none cannot. The row
// must not claim an exclusion the launch does not have, under either
// boundary, and must not carry the caveat once the namespace is its own.
func TestExplainX11CaveatFollowsTheNetworkNamespace(t *testing.T) {
	newPrepared := func() *Prepared {
		return &Prepared{
			Manifest: &manifest.Manifest{ID: "claude"},
			BinPath:  "/opt/claude/claude",
			Vars:     map[string]string{"data": t.TempDir()},
			Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
		}
	}
	policy := func(boundary, mode string) config.SandboxPackage {
		return config.SandboxPackage{SandboxPolicy: config.SandboxPolicy{
			Boundary: boundary,
			Net:      &manifest.SandboxNet{Mode: mode},
			Features: map[string]bool{"x11": false},
		}}
	}
	for _, tc := range []struct {
		name     string
		boundary string
		mode     string
		reaches  bool
	}{
		{"hardened on the host namespace", "hardened", "host", true},
		{"hardened with its own namespace", "hardened", "none", false},
		{"scoped on the host namespace", "scoped", "host", true},
		{"scoped with its own namespace", "scoped", "none", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Sandbox: config.Sandbox{
				Packages: map[string]config.SandboxPackage{"claude": policy(tc.boundary, tc.mode)},
			}}
			// See the comment in TestExplainSandboxReportsEphemeralHomeAndPersist:
			// a returned error may just be this host's readiness section, not a
			// policy problem.
			out, err := ExplainSandbox(newPrepared(), cfg, "", plainPrinter())
			if err != nil {
				t.Logf("host readiness (environment-dependent, not under test): %v", err)
			}
			if got := strings.Contains(out, "abstract X11 socket still reachable"); got != tc.reaches {
				t.Errorf("caveat present = %v, want %v:\n%s", got, tc.reaches, out)
			}
		})
	}
}

// A session bus on an abstract address (dbus-launch setups) is reachable
// through the network namespace, so while the host namespace is shared the
// dbus row must not claim the bus is masked or unreachable.
func TestExplainAbstractSessionBusCaveatFollowsTheNetworkNamespace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		address string
		mode    string
		dbus    bool
		reaches bool
	}{
		{"masked on the host namespace", "unix:abstract=/tmp/dbus-test,guid=0123", "host", false, true},
		{"portal proxy on the host namespace", "unix:abstract=/tmp/dbus-test", "host", true, true},
		{"masked with its own namespace", "unix:abstract=/tmp/dbus-test", "none", false, false},
		{"filesystem bus", "unix:path=/run/user/1000/bus", "host", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DBUS_SESSION_BUS_ADDRESS", tc.address)
			p := &Prepared{
				Manifest: &manifest.Manifest{ID: "claude"},
				BinPath:  "/opt/claude/claude",
				Vars:     map[string]string{"data": t.TempDir()},
				Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
			}
			cfg := &config.Config{Sandbox: config.Sandbox{
				Packages: map[string]config.SandboxPackage{"claude": {SandboxPolicy: config.SandboxPolicy{
					Boundary: "hardened",
					Net:      &manifest.SandboxNet{Mode: tc.mode},
					Features: map[string]bool{"dbus": tc.dbus},
				}}},
			}}
			// A returned error may be this host's readiness section, not a
			// policy problem.
			out, err := ExplainSandbox(p, cfg, "", plainPrinter())
			if err != nil {
				t.Logf("host readiness (environment-dependent, not under test): %v", err)
			}
			if got := strings.Contains(out, "abstract session bus still reachable"); got != tc.reaches {
				t.Errorf("caveat present = %v, want %v:\n%s", got, tc.reaches, out)
			}
		})
	}
}

func TestPackageEnvCannotMoveRuntimeMasks(t *testing.T) {
	hostRuntime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", hostRuntime)
	busSocket := filepath.Join(hostRuntime, "bus")
	if err := os.WriteFile(busSocket, nil, 0600); err != nil {
		t.Fatal(err)
	}
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "tool"},
		BinPath:  "/opt/tool/tool",
		Vars:     map[string]string{"data": t.TempDir()},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	policy := finalized(t, &PackageSandbox{Home: "isolated", Net: NetPolicy{Mode: "none"}})
	args, err := sandboxArgs(p, policy, "/work", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if indexSequence(args, []string{"--ro-bind", "/dev/null", busSocket}) < 0 {
		t.Errorf("the host bus must stay masked whatever the package env says: %v", args)
	}
}
