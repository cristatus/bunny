package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/charmbracelet/log"
)

// hardenedEnv carries the launch facts the hardened planner needs beyond the
// policy itself.
type hardenedEnv struct {
	cwd, hostHome, runtimeDir, isolatedHome string
	envValues                               map[string]string
	overrides                               map[string]string
	disabled                                map[string]bool
	masks                                   []maskEntry
}

// buildHardenedPlan turns the filesystem model from a blacklist into an
// allowlist: read-only host root, hidden host home and mount roots, private
// /run, /tmp, and /var/tmp, and explicit grants. PID, IPC, and UTS isolation,
// a new session, fresh procfs, a minimal /dev, and a full capability drop are
// part of the boundary, not optional toggles. Descendant user namespaces stay
// permitted so Chromium can build its own zygote sandbox.
func buildHardenedPlan(p *Prepared, policy *PackageSandbox, plan sandboxPlan, net netPlan, env hardenedEnv) (sandboxPlan, error) {
	read, write, err := effectiveGrants(policy, env.hostHome)
	if err != nil {
		return sandboxPlan{}, err
	}
	plan.context.FSRead = read
	plan.context.FSWrite = write
	plan.context.WritableRoots = slices.Clone(write)
	if dataDir := p.Vars["data"]; dataDir != "" {
		plan.context.WritableRoots = append(plan.context.WritableRoots, dataDir)
	}
	plan.context.WritableRoots = dedupSorted(plan.context.WritableRoots)

	// The filtered portal bus exists only at the boundary-establishing layer:
	// inside an existing hardened sandbox the raw bus is already unreachable,
	// so a nested proxy has nothing to connect to. Non-host network modes
	// exclude the proxy too — portals execute on the host side with host
	// network access, which is an escape from network isolation.
	if policy.feature("dbus") && net.mode == "host" {
		plan.proxy = newDBusProxySpec(plan.launch)
		env.overrides["DBUS_SESSION_BUS_ADDRESS"] = "unix:path=" + filepath.Join(env.runtimeDir, "bus")
		delete(env.disabled, "dbus")
	}

	roots := protectedRoots(env.hostHome)

	args := []string{
		"--ro-bind", "/", "/",
		"--dev", "/dev",
		"--proc", "/proc",
		"--tmpfs", "/tmp",
		"--tmpfs", "/var/tmp",
		"--tmpfs", "/run",
	}
	for _, root := range []string{"/mnt", "/media"} {
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			args = append(args, "--tmpfs", root)
		}
	}
	args = append(args, "--tmpfs", env.hostHome)

	// The default read-only working directory mounts before package state and
	// explicit grants, so a cwd that happens to contain them cannot demote
	// their access; an explicit cwd: write or hidden is deliberate policy and
	// mounts after them instead. A cwd that is a protected root or an
	// ancestor of one (launching from $HOME or /) would re-expose what the
	// baseline hid, so the default read simply leaves it masked rather than
	// binding it back.
	cwdEscapes := grantEscapesBaseline(resolveReal(env.cwd), roots)
	switch {
	case policy.FS.Cwd == "read" && !cwdEscapes:
		args = append(args, "--ro-bind", env.cwd, env.cwd)
	case policy.FS.Cwd == "read":
		// Dropping the default cwd bind is correct here but invisible: the
		// package starts with no view of where it was launched, and its own
		// error is all the user gets. fs.cwd: write refuses the same launch
		// out loud; the default must not stay quiet about it.
		plan.cwdMasked = true
		plan.notices = append(plan.notices, fmt.Sprintf(
			"%s: the working directory %s is a protected root, so it is not visible inside the sandbox; launch from a project directory instead",
			p.Manifest.ID, env.cwd))
	}

	// Writable state: the package's own data tree (which contains its
	// isolated home) and nothing else of Bunny's. Bunny's control state is
	// bound read-only further down, so a shim can resolve a package but no
	// mutation command works inside.
	if dataDir := p.Vars["data"]; dataDir != "" {
		args = append(args, "--bind", dataDir, dataDir)
	}
	// An ephemeral home overlays its own subtree of the data bind above:
	// reads see the seed, writes land in a discardable tmpfs upper. A clean
	// home instead replaces it outright with an empty tmpfs, no seed at all.
	// Both are layered after the data bind so they win for that specific path.
	args = append(args, ephemeralOverlayArgs(policy, env.isolatedHome, plan.pin)...)
	args = append(args, cleanHomeArgs(policy, env.isolatedHome)...)

	// Automatic read-only grants derive from the prepared package, its
	// resolved providers, and Bunny's own layout, so a shim keeps working
	// inside the boundary. They mount after the writable data bind and before
	// explicit grants: read-only on Bunny's install roots, and a policy can
	// still widen a specific path to write.
	for _, grant := range autoReadGrants(p, roots) {
		args = bindIfExists(args, "--ro-bind", grant)
	}
	for _, grant := range read {
		args = append(args, "--ro-bind", grant, grant)
	}
	for _, grant := range write {
		args = append(args, "--bind", grant, grant)
	}
	switch policy.FS.Cwd {
	case "write":
		if cwdEscapes {
			return sandboxPlan{}, fmt.Errorf(
				"sandbox cwd %s is a protected root or an ancestor of one: %s asks for fs.cwd: write, which would undo the hidden host home; run from a project directory instead",
				env.cwd, policySource(policy))
		}
		args = append(args, "--bind", env.cwd, env.cwd)
		// The bind makes it a writable root like any other, and the effective
		// list is what a nested child consults for a redirected home and what
		// --explain reads to describe the project.
		plan.context.WritableRoots = dedupSorted(append(plan.context.WritableRoots, env.cwd))
	case "hidden":
		args = append(args, "--tmpfs", env.cwd)
	}
	// After every writable bind, so a grant covering ~/.config cannot hand
	// the payload its own policy.
	configArgs, configDir, err := readOnlyConfigArgs(p.ConfigFile, plan.context.WritableRoots, true)
	if err != nil {
		return sandboxPlan{}, err
	}
	plan.configDir = configDir
	args = append(args, configArgs...)
	reprotectArgs, ensureDirs, err := reprotectLayoutArgs(p, plan.context.WritableRoots)
	if err != nil {
		return sandboxPlan{}, err
	}
	plan.ensureDirs = append(plan.ensureDirs, ensureDirs...)
	args = append(args, reprotectArgs...)

	// The baseline's private /run swallows the resolver configuration: on a
	// systemd-resolved host /etc/resolv.conf is a symlink into /run, so it
	// dangles inside and every name lookup fails. Host networking has nothing
	// to gain from hiding it — the package can reach the network regardless —
	// so bind the real file back. Restricted modes deliberately keep it
	// masked, and the pasta path installs its own resolv.conf instead.
	if net.mode == "host" {
		args = append(args, hostResolverBinds()...)
	}

	args = append(args, "--perms", "0700", "--dir", env.runtimeDir)
	env.overrides["XDG_RUNTIME_DIR"] = env.runtimeDir
	args = append(args, hardenedIntegrationBinds(policy, env, env.overrides)...)
	if plan.proxy != nil {
		args = append(args, "--bind", plan.proxy.socketPath, filepath.Join(env.runtimeDir, "bus"))
	}
	if plan.pasta != nil {
		args = append(args, "--ro-bind", plan.pasta.resolvPath, resolvConfBindTarget())
	}
	persistArgs, err := ephemeralPersistArgs(policy, env.isolatedHome, plan.pin)
	if err != nil {
		return sandboxPlan{}, err
	}
	args = append(args, persistArgs...)
	// Hide mounts win over persisted directories, including their descendants.
	args = append(args, maskMountArgs(env.masks)...)
	if net.unsharesNet() {
		args = append(args, "--unshare-net")
	}
	args = append(args,
		"--unshare-pid", "--unshare-ipc", "--unshare-uts",
		"--new-session", "--cap-drop", "ALL", "--die-with-parent",
	)
	// Compute the payload env last: hardenedIntegrationBinds and the proxy
	// block above may have added XAUTHORITY, XDG_RUNTIME_DIR, or the bus
	// address to env.overrides.
	plan.env = sandboxEnv(p.Env, env.overrides, env.disabled, newEnvFilter(policy.Env, p.Injected))
	args = append(args, payloadEnvArgs(plan.env)...)

	plan.args = args
	plan.tail = execTail(env.cwd, p)
	plan.needsLayer = true
	return plan, nil
}

// hostResolverBinds re-exposes the DNS configuration the private /run hides.
// Only a resolv.conf that resolves into /run needs it; anywhere else the
// read-only root bind already covers it.
func hostResolverBinds() []string {
	target, err := filepath.EvalSymlinks("/etc/resolv.conf")
	if err != nil || !strings.HasPrefix(target, "/run/") {
		return nil
	}
	return []string{"--ro-bind", target, target}
}

// protectedRoots are the mount points the hardened baseline establishes as
// hidden or private. A grant or cwd bound back over one of these, or over an
// ancestor of one, would re-expose the real host content the baseline hid, so
// such paths are refused; a proper descendant (~/Projects, /run/foo) is an
// explicit, scoped grant and is allowed.
//
// Each root is listed under its resolved name too. Candidates are checked
// resolved, so on a host where /home is a symlink to /var/home the literal
// root alone would never match a path under it, and launching from $HOME
// would bind the real home back over its tmpfs.
func protectedRoots(hostHome string) []string {
	roots := []string{hostHome, "/run", "/tmp", "/var/tmp", "/mnt", "/media", "/dev", "/proc"}
	for _, root := range slices.Clone(roots) {
		if real := resolveReal(root); real != root {
			roots = append(roots, real)
		}
	}
	return roots
}

// grantEscapesBaseline reports whether binding path back would uncover a
// protected root: path is "/", equals a protected root, or is an ancestor of
// one.
func grantEscapesBaseline(path string, roots []string) bool {
	if path == "/" {
		return true
	}
	for _, root := range roots {
		if path == root || isAncestor(path, root) {
			return true
		}
	}
	return false
}

func isAncestor(ancestor, path string) bool {
	rel, err := filepath.Rel(ancestor, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../")
}

// resolveReal returns path with symlinks resolved, so a link pointing at a
// protected root cannot slip a grant past grantEscapesBaseline. It falls back
// to the original path when resolution fails (e.g. a not-yet-existing cwd).
func resolveReal(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

// effectiveGrants expands and verifies the filesystem grants. Grant
// targets must already exist and resolve against the real host home; a
// missing path fails closed rather than causing Bunny to mutate the host. A
// grant that would re-expose a protected root (via its literal path or a
// symlink) is refused. A write grant implies read access.
func effectiveGrants(policy *PackageSandbox, hostHome string) (read, write []string, err error) {
	roots := protectedRoots(hostHome)
	expand := func(raw []string, kind string) ([]string, error) {
		out := make([]string, 0, len(raw))
		for _, entry := range raw {
			path := expandHome(entry, hostHome)
			if _, err := os.Stat(path); err != nil {
				if os.IsNotExist(err) {
					return nil, fmt.Errorf("sandbox fs.%s path %s does not exist: grants fail closed rather than creating host paths", kind, path)
				}
				return nil, fmt.Errorf("inspect sandbox fs.%s path %s: %w", kind, path, err)
			}
			if grantEscapesBaseline(path, roots) || grantEscapesBaseline(resolveReal(path), roots) {
				return nil, fmt.Errorf("sandbox fs.%s path %s would re-expose a protected root; grant a specific subdirectory instead", kind, path)
			}
			out = append(out, path)
		}
		return dedupSorted(out), nil
	}
	if policy.FS.ReadSet {
		if read, err = expand(policy.FS.Read, "read"); err != nil {
			return nil, nil, err
		}
	}
	if policy.FS.WriteSet {
		if write, err = expand(policy.FS.Write, "write"); err != nil {
			return nil, nil, err
		}
	}
	return read, write, nil
}

// autoReadGrants lists the read-only paths a hardened package needs to run at
// all: its install tree, its resolved providers' trees, the Bunny executable,
// and Bunny's own layout so a shim inside the sandbox can resolve a package
// the policy never named. Deriving the layout beats asking for it in `fs.read`
// — $BUNNY_HOME moves the root, so a hand-written grant is a copy of Bunny's
// own settings that breaks when it changes or the config moves to another
// machine.
//
// An automatic grant that would re-expose a protected root is dropped rather than
// refused: a $BUNNY_HOME inside one is legal, and losing shim re-entry is the
// containable failure. Explicit grants still error,
// because there the user named the path and means it.
//
// Grants are bound at the paths they name, which is where the package and its
// shims look for them. {app} and the providers' trees arrive resolved to their
// version in the store, since bwrap cannot mount onto a package's link; the
// link itself still resolves inside, through the install root's grant.
func autoReadGrants(p *Prepared, roots []string) []string {
	grants := make([]string, 0, len(p.DepRoots)+len(p.LayoutRoots)+2)
	if app := p.Vars["app"]; app != "" {
		grants = append(grants, app)
	}
	grants = append(grants, p.DepRoots...)
	if exe, err := os.Executable(); err == nil {
		grants = append(grants, exe)
	}
	grants = append(grants, p.LayoutRoots...)
	grants = slices.DeleteFunc(grants, func(path string) bool {
		unsafe := grantEscapesBaseline(path, roots) || grantEscapesBaseline(resolveReal(path), roots)
		if unsafe {
			log.Debug("Skipping sandbox automatic grant that would re-expose a protected root", "path", path)
		}
		return unsafe
	})
	return dedupSorted(grants)
}

// hardenedIntegrationBinds binds the enabled integrations' documented
// endpoints (the same catalog masking uses) back into the private /run and
// /tmp, and records extra variables in overrides. Endpoints are plain
// read-write binds, so the directories among them stay writable. Endpoints
// under the hidden host home cannot be bound in place; the only such file,
// .Xauthority, is redirected into the isolated home instead. The home is
// matched under both of its names, since the endpoint paths derive from the
// merged package environment (XDG_RUNTIME_DIR, SSH_AUTH_SOCK).
func hardenedIntegrationBinds(policy *PackageSandbox, env hardenedEnv, overrides map[string]string) []string {
	homes := []string{env.hostHome, resolveReal(env.hostHome)}
	var args []string
	for _, feature := range featureEndpoints {
		if feature.name == "dbus" || !policy.feature(feature.name) {
			continue
		}
		for _, path := range feature.paths(env.runtimeDir, env.hostHome, env.envValues) {
			if pathCoveredBy(path, homes) || pathCoveredBy(resolveReal(path), homes) {
				continue
			}
			args = bindIfExists(args, "--bind", path)
		}
	}
	if policy.feature("x11") && env.isolatedHome != "" {
		// The host's own XAUTHORITY first: Xwayland keeps its cookie under
		// /run, which the hardened layer hides.
		xauth := os.Getenv("XAUTHORITY")
		if !isRegularFile(xauth) {
			xauth = filepath.Join(env.hostHome, ".Xauthority")
		}
		if isRegularFile(xauth) {
			target := filepath.Join(env.isolatedHome, ".Xauthority")
			args = append(args, "--ro-bind", xauth, target)
			overrides["XAUTHORITY"] = target
		}
	}
	return args
}

// policySource names where a policy value the user may not have written came
// from, so an error about it points at something they can change.
func policySource(policy *PackageSandbox) string {
	if policy.Profile == "" {
		return "this package's sandbox policy"
	}
	return "the " + policy.Profile + " profile"
}

// reprotectLayoutArgs binds Bunny's executable, layout and control trees
// read-only again where a writable grant (fs.write, the cwd, {data}) covers
// them: the host runs those files later, so a payload that could rewrite them
// would escape. A write grant inside a re-protected tree is bound again after
// it, so a policy that widens one specific path keeps it writable, while the
// package's own {data} stays writable under the protected data root.
func reprotectLayoutArgs(p *Prepared, writable []string) (args, ensure []string, err error) {
	roots := slices.Clone(writable)
	for _, root := range writable {
		roots = append(roots, resolveReal(root))
	}
	protected := append(slices.Clone(p.LayoutRoots), p.ControlRoots...)
	if exe, exeErr := os.Executable(); exeErr == nil {
		protected = append(protected, exe)
	}
	control := make(map[string]bool, len(p.ControlRoots))
	for _, path := range p.ControlRoots {
		control[filepath.Clean(path)] = true
	}
	for _, path := range dedupSorted(protected) {
		path = filepath.Clean(path)
		real := resolveReal(path)
		if !pathCoveredBy(path, roots) && !pathCoveredBy(real, roots) {
			continue
		}
		targets := dedupSorted([]string{path, real})
		for _, target := range targets {
			_, statErr := os.Lstat(target)
			if os.IsNotExist(statErr) {
				if control[path] || control[target] || filepath.Ext(filepath.Base(target)) == "" {
					ensure = appendMissing(ensure, target)
					args = append(args, "--ro-bind", target, target)
				}
				continue
			}
			if statErr != nil {
				return nil, nil, fmt.Errorf("inspect protected path %s: %w", target, statErr)
			}
			args = append(args, "--ro-bind", target, target)
		}
		var rebound []string
		for _, target := range targets {
			for _, grant := range writable {
				under := isAncestor(target, grant) || isAncestor(target, resolveReal(grant))
				if !under || slices.Contains(rebound, grant) {
					continue
				}
				rebound = append(rebound, grant)
				args = append(args, "--bind", grant, grant)
			}
		}
	}
	return args, ensure, nil
}

// appendMissing adds values not already present, preserving order.
func appendMissing(values []string, additions ...string) []string {
	for _, value := range additions {
		if !slices.Contains(values, value) {
			values = append(values, value)
		}
	}
	return values
}
