package runtime

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cristatus/bunny/internal/config"
	"github.com/cristatus/bunny/internal/manifest"
)

func hardenedPrepared(t *testing.T) (*Prepared, string) {
	t.Helper()
	hostHome := t.TempDir()
	p := &Prepared{
		Manifest: &manifest.Manifest{ID: "tool"},
		BinPath:  "/opt/tool/tool",
		Vars:     map[string]string{"data": t.TempDir(), "app": "/opt/tool"},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir(), "DISPLAY=:0"},
	}
	return p, hostHome
}

func TestHardenedBoundaryAllowlistsTheFilesystem(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	granted := filepath.Join(hostHome, "Projects")
	writable := filepath.Join(hostHome, "scratch")
	for _, dir := range []string{granted, writable} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	policy := finalized(t, &PackageSandbox{
		Boundary: "hardened",
		FS: FSPolicy{
			Read: []string{"~/Projects"}, ReadSet: true,
			Write: []string{"~/scratch"}, WriteSet: true,
		},
	})
	plan, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	if !plan.needsLayer {
		t.Fatal("top-level hardened launch always builds its layer")
	}
	dataDir := p.Vars["data"]
	for _, want := range [][]string{
		{"--ro-bind", "/", "/"},
		{"--dev", "/dev"},
		{"--proc", "/proc"},
		{"--tmpfs", "/tmp"},
		{"--tmpfs", "/var/tmp"},
		{"--tmpfs", "/run"},
		{"--tmpfs", hostHome},
		{"--bind", dataDir, dataDir},
		{"--ro-bind", granted, granted},
		{"--bind", writable, writable},
		{"--ro-bind", "/work", "/work"}, // cwd defaults to read
		{"--unshare-net"},               // hardened network defaults to none
		{"--unshare-pid"}, {"--unshare-ipc"}, {"--unshare-uts"},
		{"--new-session"},
		{"--cap-drop", "ALL"},
		{"--die-with-parent"},
		{"--clearenv"},
	} {
		if indexSequence(plan.args, want) < 0 {
			t.Errorf("hardened args missing %v", want)
		}
	}
	// Integrations default off under hardened, so DISPLAY is never set for
	// the payload (it is dropped by --clearenv, not re-set).
	if _, ok := setenvValue(plan.args, "DISPLAY"); ok {
		t.Errorf("hardened default-off integration must not set DISPLAY: %v", plan.args)
	}
	if plan.context.Boundary != "hardened" || plan.context.NetMode != "none" {
		t.Errorf("context must carry the hardened boundary: %+v", plan.context)
	}
	if !slices.Equal(plan.context.FSRead, []string{granted}) || !slices.Equal(plan.context.FSWrite, []string{writable}) {
		t.Errorf("context must carry effective grants: %+v", plan.context)
	}
	if slices.Contains(plan.env, "DISPLAY=:0") {
		t.Errorf("hardened default-off integrations must strip their variables: %v", plan.env)
	}
}

func TestHardenedEphemeralHomeOverlaysAfterDataBind(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	dataDir := p.Vars["data"]
	home := filepath.Join(dataDir, "home")
	if err := os.MkdirAll(filepath.Join(home, ".claude", "memory"), 0755); err != nil {
		t.Fatal(err)
	}
	policy := finalized(t, &PackageSandbox{
		Boundary: "hardened", Home: "ephemeral", Persist: []string{".claude/memory"},
	})
	plan, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude", "memory"), 0755); err != nil {
		t.Fatal(err)
	}
	args := pinnedArgs(t, plan)
	dataBindAt := indexSequence(args, []string{"--bind", dataDir, dataDir})
	overlayAt := indexSequence(args, []string{"--overlay-src", home, "--tmp-overlay", home})
	if dataBindAt < 0 || overlayAt < 0 || overlayAt < dataBindAt {
		t.Fatalf("ephemeral overlay must be layered after the data bind: %v", args)
	}
	persistPath := filepath.Join(home, ".claude", "memory")
	if indexSequence(args, []string{"--bind", persistPath, persistPath}) < 0 {
		t.Errorf("hardened ephemeral persist bind missing: %v", args)
	}
}

// home: clean needs no pre-existing seed — the home directory doesn't even
// need to exist first, since a bare tmpfs has no lower layer to read.
func TestHardenedCleanHomeReplacesHomeAfterDataBind(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	dataDir := p.Vars["data"]
	home := filepath.Join(dataDir, "home")
	policy := finalized(t, &PackageSandbox{Boundary: "hardened", Home: "clean"})
	plan, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	dataBindAt := indexSequence(plan.args, []string{"--bind", dataDir, dataDir})
	tmpfsAt := indexSequence(plan.args, []string{"--tmpfs", home})
	if dataBindAt < 0 || tmpfsAt < 0 || tmpfsAt < dataBindAt {
		t.Fatalf("clean home tmpfs must be layered after the data bind: %v", plan.args)
	}
}

func TestHardenedGrantsRefuseProtectedRoots(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	// A grant equal to, or an ancestor of, a masked/private root would
	// re-expose the real host content the baseline hid.
	for name, grant := range map[string]*[]string{
		"home itself":             {"~"},
		"root":                    {"/"},
		"run":                     {"/run"},
		"var ancestor of var/tmp": {"/var"},
	} {
		policy := finalized(t, &PackageSandbox{
			Boundary: "hardened",
			FS:       FSPolicy{Read: *grant, ReadSet: true},
		})
		if _, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{}); err == nil {
			t.Errorf("%s: grant %v must be refused", name, *grant)
		}
	}
}

func TestHardenedGrantSymlinkToProtectedRootRefused(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	link := filepath.Join(hostHome, "escape")
	if err := os.Symlink("/", link); err != nil {
		t.Fatal(err)
	}
	policy := finalized(t, &PackageSandbox{
		Boundary: "hardened",
		FS:       FSPolicy{Read: []string{"~/escape"}, ReadSet: true},
	})
	if _, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{}); err == nil {
		t.Error("a grant symlinked to / must be refused")
	}
}

func TestHardenedCwdAtHomeStaysMasked(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	// Default read cwd at the home root must not rebind the (hidden) home.
	policy := finalized(t, &PackageSandbox{Boundary: "hardened"})
	plan, err := buildSandboxPlan(p, policy, hostHome, hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	if indexSequence(plan.args, []string{"--ro-bind", hostHome, hostHome}) >= 0 {
		t.Errorf("cwd at home must not re-expose the home: %v", plan.args)
	}
	if indexSequence(plan.args, []string{"--tmpfs", hostHome}) < 0 {
		t.Errorf("home must remain masked: %v", plan.args)
	}
	// An explicit write cwd at the home root is a hard error.
	policy = finalized(t, &PackageSandbox{Boundary: "hardened", FS: FSPolicy{Cwd: "write"}})
	if _, err := buildSandboxPlan(p, policy, hostHome, hostHome, sandboxContext{}); err == nil {
		t.Error("cwd: write at the home root must be refused")
	}
}

func TestHardenedGrantsFailClosedOnMissingPaths(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	policy := finalized(t, &PackageSandbox{
		Boundary: "hardened",
		FS:       FSPolicy{Read: []string{"~/does-not-exist"}, ReadSet: true},
	})
	_, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
	if err == nil || !strings.Contains(err.Error(), "fail closed") {
		t.Fatalf("missing grant must fail closed, got %v", err)
	}
}

func TestHardenedCwdModes(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	for cwdMode, want := range map[string][]string{
		"write":  {"--bind", "/work", "/work"},
		"hidden": {"--tmpfs", "/work"},
	} {
		policy := finalized(t, &PackageSandbox{Boundary: "hardened", FS: FSPolicy{Cwd: cwdMode}})
		plan, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
		if err != nil {
			t.Fatal(err)
		}
		if indexSequence(plan.args, want) < 0 {
			t.Errorf("cwd %s missing %v", cwdMode, want)
		}
	}
}

func TestHardenedRejectsSharedHomeAndScopedRejectsGrants(t *testing.T) {
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"tool": {SandboxPolicy: config.SandboxPolicy{Boundary: "hardened", Home: "shared"}},
	}}}
	if _, err := ResolvePackageSandbox(cfg, "tool", ""); err == nil {
		t.Error("hardened boundary with shared home must be rejected")
	}
	read := []string{"~/Projects"}
	cfg = &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"tool": {SandboxPolicy: config.SandboxPolicy{FS: &manifest.SandboxFS{Read: &read}}},
	}}}
	if _, err := ResolvePackageSandbox(cfg, "tool", ""); err == nil {
		t.Error("fs grants under an effective scoped boundary must be rejected")
	}
}

func TestHardenedOverBuiltinProfileForcesTTYOffWithoutError(t *testing.T) {
	cfg := &config.Config{Sandbox: config.Sandbox{Packages: map[string]config.SandboxPackage{
		"tool": {
			Profile:       config.SandboxProfileDesktop, // sets tty: true
			SandboxPolicy: config.SandboxPolicy{Boundary: "hardened"},
		},
	}}}
	got, err := ResolvePackageSandbox(cfg, "tool", "")
	if err != nil {
		t.Fatalf("built-in profiles must remain valid hardened bases: %v", err)
	}
	if got.feature("tty") {
		t.Error("hardened boundary must force tty off")
	}
	// A built-in states its net mode explicitly, so it means the same thing
	// under either boundary rather than silently picking up hardened's
	// default of none.
	if got.Net.Mode != "host" {
		t.Errorf("profile's explicit net mode should survive: %q", got.Net.Mode)
	}
}

func TestHardenedNonHostModeExcludesTheProxy(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	p.Env = append(p.Env, "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus")
	policy := finalized(t, &PackageSandbox{
		Boundary: "hardened",
		Features: map[string]bool{"dbus": true},
		Net:      NetPolicy{Mode: "none"},
	})
	plan, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.proxy != nil {
		t.Fatal("non-host network mode must exclude the portal proxy")
	}
	if !plan.forcedDBus {
		t.Error("the forced D-Bus restriction must be recorded for --explain")
	}
	if _, ok := setenvValue(plan.args, "DBUS_SESSION_BUS_ADDRESS"); ok {
		t.Errorf("hardened without a bus must not set the address for the payload: %v", plan.args)
	}
}

func TestHardenedHostModeDBusSelectsThePortalProxy(t *testing.T) {
	if _, err := FindXDGDBusProxy(); err != nil {
		t.Skip("xdg-dbus-proxy not installed")
	}
	p, hostHome := hardenedPrepared(t)
	runtimeDir := envMap(p.Env)["XDG_RUNTIME_DIR"]
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	policy := finalized(t, &PackageSandbox{
		Boundary: "hardened",
		Features: map[string]bool{"dbus": true},
		Net:      NetPolicy{Mode: "host"},
	})
	plan, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.proxy == nil {
		t.Fatal("hardened dbus: true with host networking selects the filtered proxy")
	}
	busTarget := filepath.Join(runtimeDir, "bus")
	if indexSequence(plan.args, []string{"--bind", plan.proxy.socketPath, busTarget}) < 0 {
		t.Errorf("proxy socket must be bound to the bus path: %v", plan.args)
	}
	if !slices.Contains(plan.env, "DBUS_SESSION_BUS_ADDRESS=unix:path="+busTarget) {
		t.Errorf("bus address must point at the proxy: %v", plan.env)
	}
	args := plan.proxy.proxyArgs()
	for _, want := range []string{"--filter", "--call=org.freedesktop.portal.*=*"} {
		if !slices.Contains(args, want) {
			t.Errorf("proxy args missing %q: %v", want, args)
		}
	}
}

// dropped and re-entry is what breaks, not the boundary.
func TestHardenedDropsLayoutGrantThatWouldReopenTheHostHome(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	p.LayoutRoots = []string{hostHome, filepath.Join(hostHome, "bin")}
	if err := os.MkdirAll(filepath.Join(hostHome, "bin"), 0755); err != nil {
		t.Fatal(err)
	}

	policy := finalized(t, &PackageSandbox{Boundary: "hardened"})
	plan, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatalf("a layout root at $HOME must not fail the launch: %v", err)
	}
	if indexSequence(plan.args, []string{"--ro-bind", hostHome, hostHome}) >= 0 {
		t.Errorf("the host home must stay masked: %v", plan.args)
	}
	// A subdirectory of the home is still a scoped path, so it survives.
	shims := filepath.Join(hostHome, "bin")
	if indexSequence(plan.args, []string{"--ro-bind", shims, shims}) < 0 {
		t.Errorf("a layout path below the home is scoped and must be bound: %v", plan.args)
	}
}

func TestHardenedHostNetworkKeepsResolverReachable(t *testing.T) {
	target, err := filepath.EvalSymlinks("/etc/resolv.conf")
	if err != nil || !strings.HasPrefix(target, "/run/") {
		t.Skip("host does not resolve /etc/resolv.conf into /run")
	}
	p, hostHome := hardenedPrepared(t)

	host := finalized(t, &PackageSandbox{Boundary: "hardened", Net: NetPolicy{Mode: "host"}})
	plan, err := buildSandboxPlan(p, host, "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	bindAt := indexSequence(plan.args, []string{"--ro-bind", target, target})
	tmpfsAt := indexSequence(plan.args, []string{"--tmpfs", "/run"})
	if bindAt < 0 {
		t.Fatalf("host networking must keep the resolver readable: %v", plan.args)
	}
	if tmpfsAt < 0 || bindAt < tmpfsAt {
		t.Errorf("the resolver bind must land after the private /run, or the tmpfs hides it again")
	}

	none := finalized(t, &PackageSandbox{Boundary: "hardened", Net: NetPolicy{Mode: "none"}})
	plan, err = buildSandboxPlan(p, none, "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	if indexSequence(plan.args, []string{"--ro-bind", target, target}) >= 0 {
		t.Errorf("a restricted network mode must keep the resolver masked: %v", plan.args)
	}
}

// fs.cwd: write binds the project read-write, so it belongs in the effective
// writable roots. Those are not a description: a nested child reads them to
// decide whether its redirected home is available, and --explain reads them
// to describe the project. Leaving the cwd out refused a child whose home
// lives under a directory the parent had made writable.
func TestHardenedWritableCwdJoinsTheWritableRoots(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	project := filepath.Join(hostHome, "Projects", "app")
	if err := os.MkdirAll(project, 0755); err != nil {
		t.Fatal(err)
	}
	policy := finalized(t, &PackageSandbox{Boundary: "hardened", FS: FSPolicy{Cwd: "write"}})
	plan, err := buildSandboxPlan(p, policy, project, hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(plan.context.WritableRoots, project) {
		t.Fatalf("a writable cwd must be an effective writable root: %v", plan.context.WritableRoots)
	}

	// The consequence a reader cares about: a child launched inside this
	// sandbox, whose package data lives under the project, keeps its own home.
	child := &Prepared{
		Manifest: &manifest.Manifest{ID: "child"},
		BinPath:  "/opt/child/child",
		Vars:     map[string]string{"data": filepath.Join(project, "child-data")},
		Env:      []string{"XDG_RUNTIME_DIR=" + t.TempDir()},
	}
	nested, err := buildSandboxPlan(child, finalized(t, &PackageSandbox{Home: "isolated"}), project, hostHome, plan.context)
	if err != nil {
		t.Fatalf("a child home under the writable project must be available: %v", err)
	}
	if nested.isolatedHome == "" {
		t.Error("child home was refused although the project is writable")
	}
}

// A hardened launch from the host home drops the default cwd bind, which is
// correct — binding it back would undo the emptied home — but silent: the
// package starts with no view of where it was launched and the user only
// sees whatever the package makes of that. fs.cwd: write refuses the same
// launch out loud, so the default must at least say something.
func TestHardenedMaskedCwdIsReported(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	policy := finalized(t, &PackageSandbox{Boundary: "hardened"})

	plan, err := buildSandboxPlan(p, policy, hostHome, hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.notices) != 1 || !strings.Contains(plan.notices[0], hostHome) {
		t.Fatalf("a working directory left unbound must be reported: %v", plan.notices)
	}
	if !strings.Contains(plan.notices[0], "not visible inside the sandbox") {
		t.Errorf("the notice must say what the user will observe: %q", plan.notices[0])
	}

	// An ordinary project directory is bound as usual and says nothing.
	project := filepath.Join(hostHome, "Projects", "app")
	if err := os.MkdirAll(project, 0755); err != nil {
		t.Fatal(err)
	}
	quiet, err := buildSandboxPlan(p, policy, project, hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	if len(quiet.notices) != 0 {
		t.Errorf("a bound working directory needs no notice: %v", quiet.notices)
	}
}

// On ostree hosts /home is a symlink to /var/home, so the passwd home is a
// literal path whose resolved form differs. Launching from it must still be
// recognised as the host home, not bound back over the tmpfs that hides it.
func TestHardenedCwdAtSymlinkedHomeStaysMasked(t *testing.T) {
	p, _ := hardenedPrepared(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "var", "home", "user"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "var", "home"), filepath.Join(base, "home")); err != nil {
		t.Fatal(err)
	}
	hostHome := filepath.Join(base, "home", "user")

	// os.Getwd reports $PWD when it is accurate and the resolved path when it
	// is not, so both names of the home must stay masked.
	for _, cwd := range []string{hostHome, filepath.Join(base, "var", "home", "user")} {
		plan, err := buildSandboxPlan(p, finalized(t, &PackageSandbox{Boundary: "hardened"}), cwd, hostHome, sandboxContext{})
		if err != nil {
			t.Fatal(err)
		}
		if indexSequence(plan.args, []string{"--ro-bind", cwd, cwd}) >= 0 {
			t.Errorf("cwd %s at a symlinked home must not re-expose the home: %v", cwd, plan.args)
		}
	}

	// The resolved name is the same home, so a grant naming it is refused too.
	policy := finalized(t, &PackageSandbox{
		Boundary: "hardened",
		FS:       FSPolicy{Read: []string{filepath.Join(base, "var", "home")}, ReadSet: true},
	})
	if _, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{}); err == nil {
		t.Error("a grant of the resolved home's parent must be refused")
	}
}

// The package owns {data}, so an earlier launch can swap {data}/home for a
// symlink to the host home. bwrap resolves overlay and bind sources on the
// host, so the next ephemeral launch would seed from the real home and a
// persist entry would bind the real ~/.ssh writable.
func TestHardenedRefusesASymlinkedIsolatedHome(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	if err := os.MkdirAll(filepath.Join(hostHome, ".ssh"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostHome, filepath.Join(p.Vars["data"], "home")); err != nil {
		t.Fatal(err)
	}
	for _, policy := range []*PackageSandbox{
		{Boundary: "hardened", Home: "ephemeral", Persist: []string{".ssh"}},
		{Boundary: "hardened", Home: "isolated"},
		{Boundary: "scoped", Home: "ephemeral"},
	} {
		_, err := buildSandboxPlan(p, finalized(t, policy), "/work", hostHome, sandboxContext{})
		if err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Errorf("%s/%s: a symlinked isolated home must be refused, got %v", policy.Boundary, policy.Home, err)
		}
	}
}

// Grants are bound at the paths they name. A root reached through a link,
// such as a ~/.bunny that points at another disk, has to appear at that path
// inside, where the package's own BUNNY_HOME and shims look for it.
func TestHardenedGrantsKeepTheirLiteralPaths(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	real := t.TempDir()
	root := filepath.Join(t.TempDir(), ".bunny")
	if err := os.Symlink(real, root); err != nil {
		t.Fatal(err)
	}
	p.LayoutRoots = []string{filepath.Join(root, "bin")}
	if err := os.MkdirAll(filepath.Join(real, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	grants := autoReadGrants(p, protectedRoots(hostHome))
	if !slices.Contains(grants, filepath.Join(root, "bin")) {
		t.Errorf("grants = %v, want the literal %s", grants, filepath.Join(root, "bin"))
	}
}

// A write grant over ~/.config would otherwise hand the payload its own
// sandbox policy: rewrite config.yaml and the next launch runs unsandboxed.
// Without such a grant the file stays hidden with the rest of the home.
func TestHardenedConfigStaysReadOnlyUnderAWriteGrant(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	configDir := filepath.Join(hostHome, ".config")
	p.ConfigFile = filepath.Join(configDir, "bunny", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(p.ConfigFile), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.ConfigFile, nil, 0644); err != nil {
		t.Fatal(err)
	}

	policy := finalized(t, &PackageSandbox{
		Boundary: "hardened",
		FS:       FSPolicy{Write: []string{"~/.config"}, WriteSet: true},
	})
	plan, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	bunnyDir := filepath.Dir(p.ConfigFile)
	grantAt := indexSequence(plan.args, []string{"--bind", configDir, configDir})
	configAt := indexSequence(plan.args, []string{"--ro-bind", bunnyDir, bunnyDir})
	if grantAt < 0 || configAt < grantAt {
		t.Errorf("the config directory must be re-bound read-only after the write grant: %v", plan.args)
	}

	plan, err = buildSandboxPlan(p, finalized(t, &PackageSandbox{Boundary: "hardened"}), "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	if indexSequence(plan.args, []string{"--ro-bind", bunnyDir, bunnyDir}) >= 0 {
		t.Errorf("an ungranted config directory must stay hidden, not be bound back: %v", plan.args)
	}
}

// With no config yet, protecting config.yaml alone let a payload under a
// ~/.config write grant create one, with a looser policy for its next launch.
// A config directory that is a symlink cannot be mounted over, and a payload
// able to write its parent could repoint it, so that launch is refused.
func TestHardenedProtectsAMissingOrLinkedConfigDirectory(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	configHome := filepath.Join(hostHome, ".config")
	if err := os.MkdirAll(configHome, 0755); err != nil {
		t.Fatal(err)
	}
	bunnyDir := filepath.Join(configHome, "bunny")
	p.ConfigFile = filepath.Join(bunnyDir, "config.yaml")
	policy := finalized(t, &PackageSandbox{
		Boundary: "hardened",
		FS:       FSPolicy{Write: []string{"~/.config"}, WriteSet: true},
	})

	plan, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	if indexSequence(plan.args, []string{"--ro-bind", bunnyDir, bunnyDir}) < 0 || plan.configDir != bunnyDir {
		t.Errorf("a missing config directory must be bound read-only and created at launch (configDir %q): %v", plan.configDir, plan.args)
	}
	if _, err := os.Stat(bunnyDir); !os.IsNotExist(err) {
		t.Errorf("planning must not create it: %v", err)
	}

	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, bunnyDir); err != nil {
		t.Fatal(err)
	}
	if _, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("a symlinked config directory inside a write grant must be refused, got %v", err)
	}
}

// listenUnix creates a real Unix socket at path for the test's duration.
func listenUnix(t *testing.T, path string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Skip("cannot create a unix socket:", err)
	}
	t.Cleanup(func() { l.Close() })
}

// SSH_AUTH_SOCK comes from the merged package environment and is bound
// read-write, so a manifest or config naming the home's parent would mount
// the real home writable over its tmpfs. Only a real socket outside the home
// and the protected roots is bound.
func TestHardenedAgentSocketMustBeARealSocket(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	outsideDir := t.TempDir()
	socket := filepath.Join(t.TempDir(), "agent.sock")
	listenUnix(t, socket)
	policy := finalized(t, &PackageSandbox{Boundary: "hardened", Features: map[string]bool{"agents": true}})
	for sock, wantBound := range map[string]bool{
		filepath.Dir(hostHome): false, // an ancestor of the hidden home
		"/":                    false,
		outsideDir:             false, // a directory, not a socket
		socket:                 true,
	} {
		p.Env = []string{"XDG_RUNTIME_DIR=" + t.TempDir(), "SSH_AUTH_SOCK=" + sock}
		plan, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
		if err != nil {
			t.Fatal(err)
		}
		if bound := indexSequence(plan.args, []string{"--bind", sock, sock}) >= 0; bound != wantBound {
			t.Errorf("SSH_AUTH_SOCK=%s: bound = %v, want %v: %v", sock, bound, wantBound, plan.args)
		}
	}
}

// Endpoints under the hidden home are never bound in place, and the home has
// two names on a host where /home is a symlink: a runtime directory under the
// resolved one must not bind a piece of the real home back.
func TestHardenedIntegrationSkipsEndpointsUnderTheResolvedHome(t *testing.T) {
	p, _ := hardenedPrepared(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realHome := filepath.Join(base, "var", "home", "user")
	pulse := filepath.Join(realHome, "rt", "pulse")
	if err := os.MkdirAll(pulse, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "var", "home"), filepath.Join(base, "home")); err != nil {
		t.Fatal(err)
	}
	hostHome := filepath.Join(base, "home", "user")
	p.Env = []string{"XDG_RUNTIME_DIR=" + filepath.Join(realHome, "rt")}

	policy := finalized(t, &PackageSandbox{Boundary: "hardened", Features: map[string]bool{"audio": true}})
	plan, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	if indexSequence(plan.args, []string{"--bind", pulse, pulse}) >= 0 {
		t.Errorf("an endpoint under the resolved home must not be bound: %v", plan.args)
	}
}

// Launching from the host home leaves the default read-only cwd unbound, so
// the risk summary must say the project is hidden, not read-only.
func TestExplainReportsAMaskedCwdAsHidden(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	policy := finalized(t, &PackageSandbox{Boundary: "hardened"})
	projectRow := func(cwd string) string {
		plan, err := buildSandboxPlan(p, policy, cwd, hostHome, sandboxContext{})
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(renderExplainReport(plainPrinter(), plan, policy, nil), "\n") {
			if strings.Contains(line, "project") {
				return line
			}
		}
		t.Fatal("no project row")
		return ""
	}
	if row := projectRow(hostHome); !strings.Contains(row, "hidden") {
		t.Errorf("a cwd at the host home is not bound and must read hidden: %q", row)
	}
	if row := projectRow("/work"); !strings.Contains(row, "read-only") {
		t.Errorf("an ordinary cwd is bound read-only: %q", row)
	}
}

func TestHardenedWriteGrantCannotUnprotectControlRoots(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	root := filepath.Join(hostHome, ".bunny")
	bin := filepath.Join(root, "bin")
	share := filepath.Join(root, "share")
	state := filepath.Join(root, "state")
	dataRoot := filepath.Join(root, "data")
	dataDir := filepath.Join(dataRoot, "tool")
	for _, dir := range []string{bin, share, state, dataDir, filepath.Join(dataRoot, "other")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	p.LayoutRoots = []string{bin}
	p.ControlRoots = []string{
		share, state,
		filepath.Join(root, "current"),
		filepath.Join(root, "staging"),
		filepath.Join(root, "cache"),
		dataRoot,
	}
	p.Vars["data"] = dataDir
	policy := finalized(t, &PackageSandbox{
		Boundary: "hardened",
		FS:       FSPolicy{Write: []string{"~/.bunny"}, WriteSet: true},
	})
	plan, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	grant := indexSequence(plan.args, []string{"--bind", root, root})
	if grant < 0 {
		t.Fatalf("write grant missing: %v", plan.args)
	}
	for _, path := range p.ControlRoots {
		at := lastIndexSequence(plan.args, []string{"--ro-bind", path, path})
		if at < grant {
			t.Errorf("control root %s must be ro-bound after the covering write grant: %v", path, plan.args)
		}
	}
	own := lastIndexSequence(plan.args, []string{"--bind", dataDir, dataDir})
	roData := lastIndexSequence(plan.args, []string{"--ro-bind", dataRoot, dataRoot})
	if own < roData {
		t.Errorf("the package's own data dir must be rebound writable under the protected data root: %v", plan.args)
	}
	if slices.Contains(plan.args, "--bind") && indexSequence(plan.args, []string{"--bind", filepath.Join(dataRoot, "other"), filepath.Join(dataRoot, "other")}) >= 0 {
		t.Errorf("another package's data dir was left writable: %v", plan.args)
	}
	for _, missing := range []string{filepath.Join(root, "current"), filepath.Join(root, "staging"), filepath.Join(root, "cache")} {
		if !slices.Contains(plan.ensureDirs, missing) {
			t.Errorf("missing control root %s must be ensured at exec: %v", missing, plan.ensureDirs)
		}
	}
}

func TestHardenedWriteGrantCannotUnprotectBunnyLayout(t *testing.T) {
	p, hostHome := hardenedPrepared(t)
	bin := filepath.Join(hostHome, ".local", "bunny", "bin")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatal(err)
	}
	p.LayoutRoots = []string{bin}
	policy := finalized(t, &PackageSandbox{
		Boundary: "hardened",
		FS:       FSPolicy{Write: []string{"~/.local"}, WriteSet: true},
	})
	plan, err := buildSandboxPlan(p, policy, "/work", hostHome, sandboxContext{})
	if err != nil {
		t.Fatal(err)
	}
	grant := indexSequence(plan.args, []string{"--bind", filepath.Join(hostHome, ".local"), filepath.Join(hostHome, ".local")})
	reprotect := lastIndexSequence(plan.args, []string{"--ro-bind", bin, bin})
	if grant < 0 || reprotect < grant {
		t.Errorf("the shim directory must be bound read-only after the covering write grant: %v", plan.args)
	}
}

func lastIndexSequence(values, sequence []string) int {
	for i := len(values) - len(sequence); i >= 0; i-- {
		if slices.Equal(values[i:i+len(sequence)], sequence) {
			return i
		}
	}
	return -1
}
