package runtime

import (
	"fmt"
	"os"
	"slices"
	"syscall"

	"github.com/charmbracelet/log"

	"github.com/cristatus/bunny/internal/catalog"
	"github.com/cristatus/bunny/internal/config"
	"github.com/cristatus/bunny/internal/fsutil"
	"github.com/cristatus/bunny/internal/manifest"
	"github.com/cristatus/bunny/internal/paths"
	"github.com/cristatus/bunny/internal/shim"
	"github.com/cristatus/bunny/internal/state"
	"github.com/cristatus/bunny/internal/verparse"
)

// Prepared captures everything needed to launch a binary. Built by Prepare,
// consumed by Exec.
type Prepared struct {
	Manifest *manifest.Manifest
	Binary   *manifest.Binary
	BinPath  string
	CmdArgs  []string
	Env      []string
	// Injected names the variables bunny set for this launch rather than
	// inherited from the host, so a sandbox environment policy can filter
	// what the host contributed without stripping what the package needs.
	Injected []string
	Vars     map[string]string
	// BunnyEnv anchors Bunny's root for shim re-entry after a sandbox
	// redirects HOME.
	BunnyEnv []string
	// ConfigFile is the canonical config.yaml path under Bunny's root, not
	// the redirected HOME. A sandbox binds it read-only where it
	// exists, so a package cannot rewrite the policy that governs it.
	ConfigFile string
	// DepRoots are the install trees of resolved `requires:` providers. The
	// hardened boundary binds them back read-only so a package can reach its
	// runtime dependencies without Bunny exposing anything broader.
	DepRoots []string
	// LayoutRoots are Bunny's own read-only paths from the resolved layout,
	// bound back by the hardened boundary so a shim inside the sandbox can
	// still resolve a package. Taken from the layout rather than written into
	// a policy, so they follow $BUNNY_HOME.
	LayoutRoots []string
	// ControlRoots are Bunny's host-consumed and control directories, kept
	// read-only even under a write grant that covers them.
	ControlRoots []string
}

// Launcher builds launch environments. It carries the four things every launch
// consults: where bunny keeps its files, the catalog (to read the manifests of
// `requires:` providers), the installed state (to resolve which package
// currently provides a capability), and the user's config.
//
// Env precedence, lowest to highest: the host environment, each dependency's
// manifest `env:`, this package's manifest `env:`, then the user's config
// `env:`. Manifests carry the wiring a package cannot run without (JAVA_HOME
// and friends); config is where a user adds anything else, isolation included.
type Launcher struct {
	Paths   *paths.Paths
	Catalog catalog.Loader
	State   *state.State
	Config  *config.Config // nil is valid: manifest env only
}

// Prepare resolves the named binary (or m.Bin[0] if name is empty), expands
// placeholders, ensures the per-app data dirs exist, and pulls env from the
// package's `requires:` chain.
func (l *Launcher) Prepare(m *manifest.Manifest, name string, userArgs []string) (*Prepared, error) {
	if len(m.Bin) == 0 {
		return nil, fmt.Errorf("package %q has no binaries", m.ID)
	}

	var bin *manifest.Binary
	if name == "" {
		bin = &m.Bin[0]
	} else {
		for i := range m.Bin {
			if m.Bin[i].Name == name {
				bin = &m.Bin[i]
				break
			}
		}
		if bin == nil {
			return nil, fmt.Errorf("binary %q not found in package %q", name, m.ID)
		}
	}

	vars := l.launchVars(m.ID, m.Version)
	binPath := manifest.Expand(bin.Path, vars)

	if err := os.MkdirAll(vars["data"], 0755); err != nil {
		return nil, fmt.Errorf("create data directory %s: %w", vars["data"], err)
	}
	dirs := append(slices.Clone(m.Dirs), l.Config.DirsFor(m.ID, m.Provides)...)
	for _, dir := range dirs {
		dir = manifest.Expand(dir, vars)
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("create directory %s: %w", dir, err)
		}
	}

	cmdArgs := make([]string, 0, len(bin.Args)+len(userArgs))
	for _, arg := range bin.Args {
		cmdArgs = append(cmdArgs, manifest.Expand(arg, vars))
	}
	cmdArgs = append(cmdArgs, userArgs...)

	env, depRoots, injected, err := l.buildEnv(m, vars)
	if err != nil {
		return nil, err
	}

	return &Prepared{
		Manifest:     m,
		Binary:       bin,
		BinPath:      binPath,
		CmdArgs:      cmdArgs,
		Env:          env,
		Injected:     injected,
		Vars:         vars,
		BunnyEnv:     l.Paths.RuntimeEnv(),
		ConfigFile:   l.Paths.UserConfigFile(),
		DepRoots:     depRoots,
		LayoutRoots:  l.Paths.LayoutRoots(),
		ControlRoots: l.Paths.ControlRoots(),
	}, nil
}

// launchVars is Vars for a launch: {app} names the version the package's link
// points at now, not the link. A process keeps that tree for its whole run,
// so a JAVA_HOME or a classpath built from {app} does not move to another
// version when an update switches the link underneath it. Without a link to
// resolve, {app} stays the package's path.
func (l *Launcher) launchVars(id, version string) map[string]string {
	vars := l.Paths.Vars(id, version)
	if tree, err := fsutil.LinkTarget(vars["app"]); err == nil {
		vars["app"] = tree
	}
	return vars
}

// PrepareGlobal builds a Prepared for a runtime-installed global executable
// (e.g. an `npm -g` binary) owned by provider package m. It applies the
// provider's env (+ requires chain) and execs exePath directly — no manifest
// bin: lookup, since the executable was installed at runtime, not by bunny.
func (l *Launcher) PrepareGlobal(m *manifest.Manifest, exePath string, userArgs []string) (*Prepared, error) {
	vars := l.launchVars(m.ID, m.Version)
	env, depRoots, injected, err := l.buildEnv(m, vars)
	if err != nil {
		return nil, err
	}
	return &Prepared{
		Manifest:     m,
		BinPath:      exePath,
		CmdArgs:      slices.Clone(userArgs),
		Env:          env,
		Injected:     injected,
		Vars:         vars,
		BunnyEnv:     l.Paths.RuntimeEnv(),
		ConfigFile:   l.Paths.UserConfigFile(),
		DepRoots:     depRoots,
		LayoutRoots:  l.Paths.LayoutRoots(),
		ControlRoots: l.Paths.ControlRoots(),
	}, nil
}

// buildEnv layers the launch environment in precedence order: host, then the
// `requires:` chain, then the package's own manifest env with the user's
// config env on top. It also reports the resolved providers' install trees,
// which the hardened sandbox binds back read-only.
func (l *Launcher) buildEnv(m *manifest.Manifest, vars map[string]string) (env, depRoots, injected []string, err error) {
	builder := newEnvBuilder(os.Environ())
	depRoots, err = l.mergeDepEnv(builder, m.Requires)
	if err != nil {
		return nil, nil, nil, err
	}
	builder.Overlay(l.Config.OverlayEnv(m.Env, m.ID, m.Provides), vars)
	return builder.List(), depRoots, builder.Injected(), nil
}

// mergeDepEnv resolves each requirement to a provider package and appends that
// package's env (with placeholder expansion). A missing or unreadable
// dependency is a warning, not a hard stop: launching degraded (against
// whatever the host provides) is preferable to refusing to run the program at
// all. Explicit project pins instead fail closed on missing, incompatible, or
// changed providers. `bunny doctor` surfaces unmet requirements for the user.
func (l *Launcher) mergeDepEnv(builder *envBuilder, reqs []string) ([]string, error) {
	var depRoots []string
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("resolve dependencies: %w", err)
	}
	for _, req := range reqs {
		capability, minMajor, hasMin := manifest.ParseRequirement(req)

		var providerID string
		pin, err := shim.ResolveProjectVersion(cwd, capability)
		if err != nil {
			return nil, err
		}
		if pin != nil {
			if err := pin.CheckInstalled(l.State); err != nil {
				return nil, err
			}
			providerID = pin.PackageID()
			if hasMin && verparse.MajorInt(l.State.VersionOf(providerID)) < minMajor {
				return nil, fmt.Errorf("%s %s pinned in %s does not satisfy %s; update the project pin to a compatible provider", capability, pin.Value, pin.Source, req)
			}
		} else if hasMin {
			providerID = l.State.ResolveProviderMin(capability, minMajor)
		} else {
			providerID = l.State.ResolveProvider(req)
		}
		if providerID == "" {
			log.Debug("Launching without required dependency", "requires", req)
			continue
		}

		dep, err := l.Catalog.Load(providerID)
		if err != nil {
			if pin != nil {
				return nil, fmt.Errorf("load pinned dependency %s: %w", providerID, err)
			}
			log.Debug("Launching without required dependency env (manifest unavailable)", "requires", req, "provider", providerID, "error", err)
			continue
		}
		depVars := l.launchVars(providerID, dep.Version)
		if app := depVars["app"]; app != "" {
			depRoots = append(depRoots, app)
		}
		// A dependency's config env applies too, so that pointing, say, the jdk
		// capability at a different JAVA_HOME is honoured by every tool that
		// requires it, not just by launching the jdk directly. Key on what the
		// dependency provides, falling back to the capability that was asked
		// for when the manifest does not say.
		depCapability := dep.Provides
		if depCapability == "" {
			depCapability = capability
		}
		builder.Overlay(l.Config.OverlayEnv(dep.Env, providerID, depCapability), depVars)
	}
	return depRoots, nil
}

func directExec(p *Prepared) error {
	args := append([]string{p.BinPath}, p.CmdArgs...)
	log.Debug("Direct exec", "binary", p.BinPath, "args", p.CmdArgs)
	env, err := inheritSandboxEnv(p.Env)
	if err != nil {
		return err
	}
	return syscall.Exec(p.BinPath, args, env)
}
