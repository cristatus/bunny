// Package doctor implements the `bunny doctor` health check.
//
// Each check returns a Result; the caller renders them as a table. Checks
// are pure-ish (no globals beyond the actual environment they probe), so
// they're easy to add and easy to read.
package doctor

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cristatus/bunny/internal/config"
	"github.com/cristatus/bunny/internal/fsutil"
	"github.com/cristatus/bunny/internal/paths"
	"github.com/cristatus/bunny/internal/runtime"
	"github.com/cristatus/bunny/internal/shim"
)

// executable reports the running binary. A var so tests can place it inside a
// layout they control.
var executable = os.Executable

// PinState is the slice of state.State PinResolution needs.
type PinState interface {
	shim.PinState
}

// Severity classifies a check outcome.
type Severity int

const (
	OK Severity = iota
	Warn
	Fail
)

// Result is one row in the doctor table.
type Result struct {
	Name     string
	Detail   string
	Severity Severity
	Fix      string // suggested command to remedy a Warn/Fail, if any
}

// CatalogSource is one configured catalog for catalogChecks to report on.
type CatalogSource struct {
	Name string
	// Location is the checkout path or the catalog URL, already resolved.
	Location string
	Checkout bool
	Present  bool
}

// RunAll runs the standard set of checks and returns one Result per check.
// cats are the configured catalogs, in the order they resolve.
func RunAll(p *paths.Paths, cats []CatalogSource) []Result {
	return slices.Concat([]Result{
		layoutCheck(p),
		strayBinaryCheck(p),
		configCheck(p),
	}, catalogChecks(cats), []Result{
		pathOnPathCheck(p.Bin()),
		bwrapCheck(),
		userNamespaceCheck(),
		waylandCheck(),
		x11Check(),
		audioCheck(),
		gpuCheck(),
	})
}

// layoutCheck reports the active root and verifies the directories bunny
// writes to under it.
func layoutCheck(p *paths.Paths) Result {
	const name = "BUNNY_HOME"
	for _, dir := range []string{p.Root, p.State(), p.Cache(), p.Bin()} {
		info, err := os.Stat(dir)
		if os.IsNotExist(err) {
			continue // created lazily on first install
		}
		if err != nil {
			return Result{Name: name, Detail: fmt.Sprintf("unreadable: %s", dir), Severity: Fail}
		}
		if !info.IsDir() {
			return Result{Name: name, Detail: fmt.Sprintf("not a directory: %s", dir), Severity: Fail}
		}
	}
	return Result{Name: name, Detail: tilde(p.Root), Severity: OK}
}

// strayBinaryCheck reports a running binary that belongs to a root other than
// the one bunny resolved. $BUNNY_HOME selects the root on every invocation, so
// an install under a custom root reached from a shell missing that variable
// resolves to ~/.bunny while its binary, shims, and packages all sit elsewhere.
// No other check can see it: PATH holds that root's bin dir, and every check
// passes against an empty ~/.bunny.
//
// A binary outside the resolved bin dir is ordinary otherwise, a build in a
// source tree being the common case, so this only warns when the binary sits in
// another root's bin dir. A sibling state file is what identifies one, and it
// also means there is something there to be cut off from.
func strayBinaryCheck(p *paths.Paths) Result {
	const name = "binary"
	exe, err := executable()
	if err != nil {
		return Result{Name: name, Detail: "cannot determine the running binary: " + err.Error(), Severity: Warn}
	}
	dir := filepath.Dir(exe)
	if dir == p.Bin() || dir == resolveDir(p.Bin()) {
		return Result{Name: name, Detail: tilde(exe), Severity: OK}
	}
	root := filepath.Dir(dir)
	if _, err := os.Stat(paths.At(root).StateFile()); err != nil {
		return Result{Name: name, Detail: tilde(exe), Severity: OK}
	}
	return Result{
		Name:     name,
		Detail:   fmt.Sprintf("%s belongs to the install at %s, which is not the active root", tilde(exe), tilde(root)),
		Severity: Warn,
		Fix:      "export " + paths.EnvHome + "=" + root,
	}
}

// configCheck names the user config path whether or not it exists. Absence is
// not a problem (bunny's defaults are the no-config behaviour), but the file
// is the only place data isolation and sandbox policy are set, so doctor
// is where someone finds out where to put it.
func configCheck(p *paths.Paths) Result {
	path := p.UserConfigFile()
	if _, err := os.Stat(path); err != nil {
		return Result{Name: "config", Detail: "using defaults, none at " + path, Severity: OK}
	}
	return Result{Name: "config", Detail: path, Severity: OK}
}

// catalogChecks reports one row per catalog, in resolution order. An absent
// checkout is normal, so it warns only when nothing is left to serve a package.
func catalogChecks(cats []CatalogSource) []Result {
	usable := slices.ContainsFunc(cats, func(c CatalogSource) bool { return c.Present })
	results := make([]Result, 0, len(cats))
	for _, c := range cats {
		r := Result{Name: "catalog:" + c.Name, Detail: "remote: " + c.Location}
		switch {
		case !c.Checkout:
		case c.Present:
			r.Detail = "local: " + tilde(c.Location)
		default:
			r.Detail = "local: " + tilde(c.Location) + " (absent)"
			if !usable {
				r.Severity = Warn
			}
		}
		results = append(results, r)
	}
	return results
}

// tilde abbreviates $HOME so the roots stay readable on one line.
func tilde(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == home {
		return "~"
	}
	if after, ok := strings.CutPrefix(path, home+string(os.PathSeparator)); ok {
		return "~" + string(os.PathSeparator) + after
	}
	return path
}

// onPath reports whether dir is an entry of $PATH, compared cleaned so a
// trailing slash names the same directory.
func onPath(dir string) bool {
	return slices.ContainsFunc(filepath.SplitList(os.Getenv("PATH")), func(entry string) bool {
		return entry != "" && filepath.Clean(entry) == filepath.Clean(dir)
	})
}

func pathOnPathCheck(binDir string) Result {
	if onPath(binDir) {
		return Result{Name: "PATH", Detail: fmt.Sprintf("contains %s", binDir), Severity: OK}
	}
	return Result{
		Name:     "PATH",
		Detail:   fmt.Sprintf("does not contain %s", binDir),
		Severity: Warn,
		Fix:      "bunny setup",
	}
}

// SandboxNeeds says which optional sandbox helpers the user's configured
// policies actually require. Checks run only for what is needed: an active
// sandbox must not silently degrade, but an absent helper nobody asked for is
// not a finding.
type SandboxNeeds struct {
	Private      bool // some policy selects net.mode: private
	Egress       bool // some policy configures an egress allowlist
	HardenedDBus bool // some hardened policy enables the filtered bus
	Ephemeral    bool // some policy selects home: ephemeral
}

// SandboxNeedsFrom resolves each configured package through the same policy
// resolution a launch uses, so doctor's advice cannot drift from what launch
// actually requires. A policy that fails to resolve is skipped — the launch
// error is the better report.
func SandboxNeedsFrom(cfg *config.Config) SandboxNeeds {
	var needs SandboxNeeds
	if cfg == nil {
		return needs
	}
	for id := range cfg.Sandbox.Packages {
		policy, err := runtime.ResolvePackageSandbox(cfg, id, "")
		if err != nil {
			continue
		}
		needs.Private = needs.Private || policy.Net.Mode == "private"
		needs.Egress = needs.Egress || policy.Net.EgressSet
		// A non-host network mode forces D-Bus off and runs no proxy, so it
		// creates no proxy dependency.
		needs.HardenedDBus = needs.HardenedDBus ||
			(policy.Boundary == "hardened" && policy.Features["dbus"] && policy.Net.Mode == "host")
		needs.Ephemeral = needs.Ephemeral || policy.Home == "ephemeral"
	}
	return needs
}

// InstalledState is the installed-package lookup the sandbox policy check
// needs: a config can arm a package that was later uninstalled, and that
// entry is dead weight the user should hear about once rather than discover
// as a launch error.
type InstalledState interface {
	IsInstalled(id string) bool
}

// SandboxPolicyChecks validates every armed package's policy the way a launch
// resolves it. Nothing else does this ahead of time: a hide path that was
// deleted or a grant that moved stays silent until the next launch of that
// package fails.
func SandboxPolicyChecks(cfg *config.Config, state InstalledState) []Result {
	const name = "Sandbox policies"
	if cfg == nil || len(cfg.Sandbox.Packages) == 0 {
		return []Result{{Name: name, Detail: "no packages armed", Severity: OK}}
	}
	ids := slices.Sorted(maps.Keys(cfg.Sandbox.Packages))

	var broken []brokenPolicy
	var missing []string
	for _, id := range ids {
		if state != nil && !state.IsInstalled(id) {
			missing = append(missing, id)
			continue
		}
		if err := runtime.CheckPackagePolicy(cfg, id); err != nil {
			broken = append(broken, brokenPolicy{id: id, reason: err.Error()})
		}
	}

	results := []Result{policyResult(name, len(ids)-len(missing), broken)}
	if len(missing) > 0 {
		results = append(results, Result{
			Name:     "Sandbox arming",
			Detail:   fmt.Sprintf("%d armed package(s) not installed: %s", len(missing), strings.Join(missing, ", ")),
			Severity: Warn,
			Fix:      "bunny install " + missing[0],
		})
	}
	return results
}

// brokenPolicy is one armed package whose policy will not resolve, with the
// reason a launch would print.
type brokenPolicy struct{ id, reason string }

// policyResult reports the first failure in full — the reason is the value,
// and one row cannot carry several — and names the rest so nothing is
// hidden behind a count.
func policyResult(name string, checked int, broken []brokenPolicy) Result {
	switch {
	case len(broken) > 0:
		detail := broken[0].id + ": " + broken[0].reason
		if rest := broken[1:]; len(rest) > 0 {
			ids := make([]string, len(rest))
			for i, p := range rest {
				ids[i] = p.id
			}
			detail += fmt.Sprintf(" (and %d more: %s)", len(rest), strings.Join(ids, ", "))
		}
		return Result{Name: name, Detail: detail, Severity: Fail, Fix: "bunny run --explain " + broken[0].id}
	case checked == 0:
		return Result{Name: name, Detail: "no armed package is installed", Severity: OK}
	default:
		return Result{Name: name, Detail: fmt.Sprintf("%d armed policy(ies) resolve", checked), Severity: OK}
	}
}

// SandboxToolingChecks reports on pasta, nft, and xdg-dbus-proxy for the
// policies that need them. Execution fails closed with the same hints; these
// rows let the user fix the host before a launch trips over it.
func SandboxToolingChecks(needs SandboxNeeds) []Result {
	var out []Result
	if needs.Private {
		out = append(out, toolCheck("pasta", runtime.FindPasta, "configured net.mode: private packages fail closed without it"))
	}
	if needs.Egress {
		out = append(out, toolCheck("nft", runtime.FindNft, "configured egress allowlists fail closed without it"))
	}
	if needs.HardenedDBus {
		out = append(out, toolCheck("dbus-proxy", runtime.FindXDGDBusProxy, "hardened packages requesting D-Bus fail closed without it"))
	}
	if needs.Ephemeral {
		out = append(out, overlayCheck())
	}
	return out
}

// overlayCheck actually builds a probe overlay-in-userns sandbox, since a
// present bwrap binary is not proof the running kernel supports unprivileged
// overlayfs (needs Linux ~5.11+): exactly the failure mode a configured
// home: ephemeral package needs surfaced, since it must fail closed rather
// than silently keep what the user asked to discard.
func overlayCheck() Result {
	const name = "overlay"
	if err := runtime.CheckOverlaySupport(); err != nil {
		return Result{
			Name:     name,
			Detail:   err.Error(),
			Severity: Fail,
			Fix:      "check your kernel version and unprivileged user namespace policy",
		}
	}
	return Result{Name: name, Detail: "unprivileged overlayfs OK", Severity: OK}
}

func toolCheck(name string, find func() (string, error), why string) Result {
	path, err := find()
	if err != nil {
		detail, _, _ := strings.Cut(err.Error(), "\n")
		return Result{Name: name, Detail: detail + "; " + why, Severity: Fail}
	}
	return Result{Name: name, Detail: path, Severity: OK}
}

func bwrapCheck() Result {
	path, err := runtime.FindBwrap()
	if err != nil {
		return Result{Name: "bwrap", Detail: err.Error(), Severity: Fail}
	}
	out, err := exec.Command(path, "--version").Output()
	if err != nil {
		return Result{Name: "bwrap", Detail: path + " found but --version failed: " + err.Error(), Severity: Warn}
	}
	return Result{Name: "bwrap", Detail: strings.TrimSpace(string(out)), Severity: OK}
}

// userNamespaceCheck confirms bwrap can actually create an unprivileged
// sandbox: a present binary is not enough on kernels with unprivileged user
// namespaces disabled (some hardened/CI kernels), which is exactly the
// failure mode an enabled per-package sandbox needs surfaced, since Bunny
// must not silently fall back to unsandboxed execution.
func userNamespaceCheck() Result {
	const name = "sandbox"
	path, err := runtime.FindBwrap()
	if err != nil {
		return Result{Name: name, Detail: "bwrap not found", Severity: Fail}
	}
	cmd := exec.Command(path, "--unshare-user", "--unshare-pid", "--ro-bind", "/", "/", "true")
	if out, err := cmd.CombinedOutput(); err != nil {
		return Result{
			Name:     name,
			Detail:   "unprivileged user namespaces unavailable: " + strings.TrimSpace(string(out)),
			Severity: Fail,
			Fix:      "check /proc/sys/kernel/unprivileged_userns_clone or your distro's AppArmor/sysctl policy",
		}
	}
	return Result{Name: name, Detail: "unprivileged user namespaces OK", Severity: OK}
}

func waylandCheck() Result {
	disp := os.Getenv("WAYLAND_DISPLAY")
	rt := os.Getenv("XDG_RUNTIME_DIR")
	if disp == "" || rt == "" {
		return Result{Name: "Wayland", Detail: "WAYLAND_DISPLAY or XDG_RUNTIME_DIR unset", Severity: Warn}
	}
	sock := filepath.Join(rt, disp)
	if _, err := os.Stat(sock); err != nil {
		return Result{Name: "Wayland", Detail: fmt.Sprintf("socket %s not found", sock), Severity: Warn}
	}
	return Result{Name: "Wayland", Detail: sock, Severity: OK}
}

func x11Check() Result {
	if _, err := os.Stat("/tmp/.X11-unix"); err != nil {
		return Result{Name: "X11", Detail: "/tmp/.X11-unix not found", Severity: Warn}
	}
	return Result{Name: "X11", Detail: "/tmp/.X11-unix", Severity: OK}
}

func audioCheck() Result {
	rt := os.Getenv("XDG_RUNTIME_DIR")
	if rt == "" {
		return Result{Name: "Audio", Detail: "XDG_RUNTIME_DIR unset", Severity: Warn}
	}
	for _, name := range []string{"pipewire-0", "pulse"} {
		if _, err := os.Stat(filepath.Join(rt, name)); err == nil {
			return Result{Name: "Audio", Detail: filepath.Join(rt, name), Severity: OK}
		}
	}
	return Result{Name: "Audio", Detail: "no PipeWire or PulseAudio socket in " + rt, Severity: Warn}
}

func gpuCheck() Result {
	if _, err := os.Stat("/dev/dri"); err != nil {
		return Result{Name: "GPU", Detail: "/dev/dri not present", Severity: Warn}
	}
	entries, err := os.ReadDir("/dev/dri")
	if err != nil || len(entries) == 0 {
		return Result{Name: "GPU", Detail: "/dev/dri empty", Severity: Warn}
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return Result{Name: "GPU", Detail: "/dev/dri: " + strings.Join(names, ", "), Severity: OK}
}

// PinResolution probes for `.bunny-version` walking up from cwd and reports
// how each pinned capability resolves to an installed package. Returns nil
// when no pin file is found — `bunny doctor` then stays silent on pinning.
func PinResolution(state PinState, cwd string) []Result {
	effective, err := shim.EffectivePins(cwd)
	if err != nil {
		return []Result{{Name: ".bunny-version", Detail: err.Error(), Severity: Fail}}
	}
	if len(effective) == 0 {
		return nil
	}
	var out []Result
	for _, cap := range slices.Sorted(maps.Keys(effective)) {
		pin := effective[cap]
		ver := pin.Value
		candidate := pin.PackageID()
		name := "Pin (" + cap + ")"
		if err := pin.CheckInstalled(state); err == nil {
			out = append(out, Result{Name: name, Detail: fmt.Sprintf("%s → %s  (%s)", ver, candidate, pin.Source), Severity: OK})
		} else {
			fix := "update the project pin"
			if !state.IsInstalled(candidate) {
				fix = "bunny install " + candidate
			}
			out = append(out, Result{
				Name:     name,
				Detail:   err.Error(),
				Severity: Fail,
				Fix:      fix,
			})
		}
	}
	return out
}

// ShimState is the slice of state.State ShimsCheck needs.
type ShimState interface {
	CommandNames() []string
	GlobalCommandNames() []string
}

// ShimsCheck walks the command names bunny's state says it manages, and only
// those: anything else someone put in the bin dir is not bunny's to judge. A
// managed name can be missing (deleted), broken (pointing at a bunny binary
// that moved), occupied by a file written over it, or shadowed by an earlier
// PATH entry, so the shell never reaches it.
func ShimsCheck(p *paths.Paths, s ShimState) Result {
	const name = "Shims"
	bunnyPath, err := shim.BunnyBinaryPath(p.Bin())
	if err != nil {
		return Result{Name: name, Detail: "cannot determine the running binary: " + err.Error(), Severity: Warn}
	}
	names := slices.Concat(s.CommandNames(), s.GlobalCommandNames())
	if len(names) == 0 {
		return Result{Name: name, Detail: "no managed commands yet", Severity: OK}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	// Shadowing only means something once the bin dir is on PATH at all;
	// until then every lookup finds some other copy, and the PATH check
	// already reports the real problem.
	binOnPath := onPath(p.Bin())
	var gone, foreign, shadowed []string
	for _, n := range names {
		path := p.Shim(n)
		// Ownership first: a missing name passes it, and then fails to
		// resolve just as a shim pointing at a moved binary does.
		if shim.CheckOwnership(p.Bin(), n, bunnyPath) != nil {
			foreign = append(foreign, n)
			continue
		}
		if _, err := os.Stat(path); err != nil {
			gone = append(gone, n)
			continue
		}
		if !binOnPath {
			continue
		}
		if found, err := exec.LookPath(n); err == nil && filepath.Clean(found) != path {
			shadowed = append(shadowed, n+" ("+found+")")
		}
	}
	var details, fixes []string
	if len(gone) > 0 {
		details = append(details, fmt.Sprintf("%d missing or broken: %s", len(gone), strings.Join(gone, ", ")))
		fixes = append(fixes, "reinstall the owning package with bunny install --force, or run bunny reshim for global tools")
	}
	if len(foreign) > 0 {
		details = append(details, fmt.Sprintf("%d occupied by another tool: %s", len(foreign), strings.Join(foreign, ", ")))
		fixes = append(fixes, "remove or rename the listed file(s) in "+tilde(p.Bin())+", then re-run bunny update or bunny reshim")
	}
	if len(shadowed) > 0 {
		details = append(details, fmt.Sprintf("%d shadowed by an earlier PATH entry: %s", len(shadowed), strings.Join(shadowed, ", ")))
		fixes = append(fixes, "put "+tilde(p.Bin())+" ahead of other directories on PATH")
	}
	switch {
	case len(gone)+len(foreign) > 0:
		return Result{Name: name, Detail: strings.Join(details, "; "), Severity: Fail, Fix: strings.Join(fixes, "; ")}
	case len(shadowed) > 0:
		return Result{Name: name, Detail: strings.Join(details, "; "), Severity: Warn, Fix: strings.Join(fixes, "; ")}
	}
	return Result{Name: name, Detail: fmt.Sprintf("%d managed command(s) resolve to bunny", len(names)), Severity: OK}
}

// LinksState is the slice of state.State LinksCheck needs.
type LinksState interface {
	IsInstalled(id string) bool
}

// LinksCheck compares each configured link with what bunny would make: an
// installed package's path should be a link into its install directory, and an
// uninstalled package's path should not hold one of bunny's.
func LinksCheck(p *paths.Paths, s LinksState, links map[string]string) []Result {
	if len(links) == 0 {
		return nil
	}
	const name = "Links"
	var failures, warnings, fixes []string
	addFix := func(fix string) {
		if !slices.Contains(fixes, fix) {
			fixes = append(fixes, fix)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(links)) {
		link := links[id]
		if p.Contains(link) {
			failures = append(failures, fmt.Sprintf("%s (%s is inside bunny's root)", id, tilde(link)))
			addFix("choose a path outside " + tilde(p.Root) + " for links." + id)
			continue
		}
		info, err := os.Lstat(link)
		installed := s.IsInstalled(id)
		if err != nil {
			if os.IsNotExist(err) {
				if installed {
					warnings = append(warnings, id+" ("+tilde(link)+")")
					addFix("reinstall the package with bunny install --force")
				}
				continue
			}
			failures = append(failures, fmt.Sprintf("%s (%s: %v)", id, tilde(link), err))
			continue
		}
		symlink := info.Mode()&os.ModeSymlink != 0
		if !installed {
			if symlink && p.OwnsLink(id, link) {
				warnings = append(warnings, fmt.Sprintf("%s (%s is stale)", id, tilde(link)))
				addFix("remove stale link(s), or let the next install or uninstall sync them")
			} else {
				failures = append(failures, fmt.Sprintf("%s (%s) is occupied by something bunny did not make", id, tilde(link)))
				addFix("move the listed path(s) aside, then reinstall the package with bunny install --force")
			}
			continue
		}
		if !symlink || !p.OwnsLink(id, link) {
			failures = append(failures, fmt.Sprintf("%s (%s) is occupied by something bunny did not make", id, tilde(link)))
			addFix("move the listed path(s) aside, then reinstall the package with bunny install --force")
			continue
		}
		target, _ := fsutil.LinkTarget(link)
		if want := p.AppDir(id); filepath.Clean(target) != filepath.Clean(want) {
			warnings = append(warnings, fmt.Sprintf("%s (%s points to %s, expected %s)", id, tilde(link), target, want))
			addFix("reinstall the package with bunny install --force")
		}
	}
	if len(failures) > 0 {
		detail := fmt.Sprintf("%d configured link(s) need attention: %s", len(failures), strings.Join(failures, "; "))
		if len(warnings) > 0 {
			detail += "; also " + strings.Join(warnings, "; ")
		}
		return []Result{{Name: name, Severity: Fail, Detail: detail, Fix: strings.Join(fixes, "; ")}}
	}
	if len(warnings) > 0 {
		return []Result{{Name: name, Severity: Warn,
			Detail: fmt.Sprintf("%d missing or stale: %s", len(warnings), strings.Join(warnings, ", ")),
			Fix:    strings.Join(fixes, "; ")}}
	}
	return []Result{{Name: name, Severity: OK, Detail: fmt.Sprintf("%d configured link(s) in place", len(links))}}
}

// resolveDir resolves symlinks in path, which os.Executable has already done
// for the running binary (/home -> /var/home, a linked ~/.bunny), or returns
// path unchanged when it cannot.
func resolveDir(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}
