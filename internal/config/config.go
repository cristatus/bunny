// Package config is the user's settings file, at config/config.yaml under
// bunny's root.
//
// It is the only place that can activate optional behavior, and — for the
// sandbox — the only place policy is written at all: data redirection and
// run-time sandboxing are inert until the user opts in here.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/cristatus/bunny/internal/catalog"
	"github.com/cristatus/bunny/internal/manifest"
	"github.com/cristatus/bunny/internal/paths"
)

// Wildcard is the Env/Dirs key that applies to every package.
const Wildcard = "*"

// Config is the on-disk shape of config.yaml.
type Config struct {
	// Catalogs lists the catalogs manifests come from, highest priority first.
	// Exhaustive: writing it replaces the default chain rather than extending
	// it, so no catalog bunny was not asked for joins the list.
	Catalogs []Catalog `yaml:"catalogs,omitempty"`

	// Env adds environment variables at launch, keyed by package id
	// ("node-22"), capability ("node"), or "*". Values expand the same
	// placeholders manifests use, so "{data}/gradle" resolves per version.
	// This is how tool-specific data redirection is expressed.
	Env map[string]map[string]string `yaml:"env,omitempty"`

	// Dirs are created before launch, keyed like Env. Most tools create their
	// own directories; this is for the ones that do not, and for values buried
	// inside a compound variable (MAVEN_ARGS) that bunny cannot parse out.
	Dirs map[string][]string `yaml:"dirs,omitempty"`

	// Links maps a package id to a path kept as a link to that package's
	// install directory, e.g. jdk-21: ~/opt/jdk-21. The link is made on
	// install, follows updates, and goes on uninstall.
	Links map[string]string `yaml:"links,omitempty"`

	// Sandbox holds reusable profiles and the package IDs the user explicitly
	// opts into run-time sandboxing. Presence in Sandbox.Packages is what
	// activates it; nothing outside this file contributes policy.
	Sandbox Sandbox `yaml:"sandbox,omitempty"`
}

// Sandbox is the user-owned activation and policy layer. There is deliberately
// no global enabled flag: each package must be named explicitly.
type Sandbox struct {
	Profiles map[string]SandboxPolicy  `yaml:"profiles,omitempty"`
	Packages map[string]SandboxPackage `yaml:"packages,omitempty"`
}

// SandboxPolicy is a reusable user policy. Feature maps merge by key and Hide
// is additive; Home and Boundary, when set, replace the inherited value.
// FS and Net reuse the manifest vocabulary: present grant/allow lists replace
// inherited ones rather than append.
type SandboxPolicy struct {
	Boundary string               `yaml:"boundary,omitempty"` // scoped | hardened
	Home     string               `yaml:"home,omitempty"`     // isolated | shared | ephemeral | clean
	Hide     []string             `yaml:"hide,omitempty"`
	Persist  []string             `yaml:"persist,omitempty"` // home-relative; ephemeral only
	Features map[string]bool      `yaml:"features,omitempty"`
	FS       *manifest.SandboxFS  `yaml:"fs,omitempty"`
	Net      *manifest.SandboxNet `yaml:"net,omitempty"`
	Env      *manifest.SandboxEnv `yaml:"env,omitempty"`
}

// SandboxPackage is one package's activated policy. Presence here activates
// the sandbox for every normal launch; there is no activation field. Profile
// selects a reusable policy, which the inline policy then overrides per key.
type SandboxPackage struct {
	Profile       string `yaml:"profile,omitempty"`
	SandboxPolicy `yaml:",inline"`
}

const (
	SandboxProfileDesktop   = "desktop"
	SandboxProfileAgent     = "agent"
	SandboxProfileOffline   = "offline"
	SandboxProfileEphemeral = "ephemeral"
	SandboxProfileClean     = "clean"
)

// builtinSandboxProfiles are the reserved policy presets, one per axis:
// desktop for device integration, offline for the network, ephemeral and
// clean for the home, agent for the boundary. Each states its net mode
// explicitly so it means the same thing under either boundary. The scoped
// profiles keep tty enabled, since interactive programs want a controlling
// terminal; agent cannot, because its boundary mandates a new session.
var builtinSandboxProfiles = map[string]SandboxPolicy{
	SandboxProfileDesktop: {
		Home: "isolated",
		Net:  &manifest.SandboxNet{Mode: "host"},
		Features: map[string]bool{
			"x11": true, "wayland": true, "dbus": true, "audio": true,
			"agents": true, "tty": true,
		},
	},
	// The only hardened built-in, and the shape every agent vendor converges
	// on: the working directory is writable, the rest of the host is
	// read-only, the host home is hidden, and the network is up because the
	// model lives behind it. Credential agents stay off — an agent acting on
	// a prompt should not be able to push, publish, or sign as you. tty is
	// off because the hardened boundary mandates the new session and PID
	// namespace; a full-screen TUI still renders over inherited stdio.
	SandboxProfileAgent: {
		Boundary: "hardened",
		Home:     "isolated",
		Net:      &manifest.SandboxNet{Mode: "host"},
		FS:       &manifest.SandboxFS{Cwd: "write"},
		Features: map[string]bool{
			"x11": false, "wayland": false, "dbus": false, "audio": false,
			"agents": false, "tty": false,
		},
	},
	SandboxProfileOffline: {
		Home: "isolated",
		Net:  &manifest.SandboxNet{Mode: "none"},
		Features: map[string]bool{
			"x11": false, "wayland": false, "dbus": false, "audio": false,
			"agents": false, "tty": true,
		},
	},
	// desktop, but HOME is discarded on exit.
	SandboxProfileEphemeral: {
		Home: "ephemeral",
		Net:  &manifest.SandboxNet{Mode: "host"},
		Features: map[string]bool{
			"x11": true, "wayland": true, "dbus": true, "audio": true,
			"agents": true, "tty": true,
		},
	},
	// desktop, but HOME is blank every run: no seed, unlike ephemeral.
	SandboxProfileClean: {
		Home: "clean",
		Net:  &manifest.SandboxNet{Mode: "host"},
		Features: map[string]bool{
			"x11": true, "wayland": true, "dbus": true, "audio": true,
			"agents": true, "tty": true,
		},
	},
}

// BuiltinSandboxProfileNames lists the reserved profile names, sorted, for
// shell completion and other listings — the single source of truth so a new
// built-in never needs a second place updated to stay completable.
func BuiltinSandboxProfileNames() []string {
	return slices.Sorted(maps.Keys(builtinSandboxProfiles))
}

// SandboxProfile resolves a built-in or user-defined profile. Built-in names
// are reserved so their behavior remains stable across machines and configs.
// The returned policy is a copy and may be safely merged by the caller.
func (c *Config) SandboxProfile(name string) (SandboxPolicy, bool) {
	if policy, ok := builtinSandboxProfiles[name]; ok {
		return cloneSandboxPolicy(policy), true
	}
	if c == nil {
		return SandboxPolicy{}, false
	}
	policy, ok := c.Sandbox.Profiles[name]
	if !ok {
		return SandboxPolicy{}, false
	}
	return cloneSandboxPolicy(policy), true
}

func cloneSandboxPolicy(policy SandboxPolicy) SandboxPolicy {
	policy.Hide = slices.Clone(policy.Hide)
	policy.Persist = slices.Clone(policy.Persist)
	policy.Features = maps.Clone(policy.Features)
	if policy.FS != nil {
		fs := *policy.FS
		fs.Read = cloneStringListPtr(policy.FS.Read)
		fs.Write = cloneStringListPtr(policy.FS.Write)
		policy.FS = &fs
	}
	if policy.Net != nil {
		net := *policy.Net
		net.Inbound = cloneStringListPtr(policy.Net.Inbound)
		net.Egress = cloneStringListPtr(policy.Net.Egress)
		policy.Net = &net
	}
	if policy.Env != nil {
		env := *policy.Env
		env.Keep = cloneStringListPtr(policy.Env.Keep)
		env.Hide = slices.Clone(policy.Env.Hide)
		policy.Env = &env
	}
	return policy
}

func cloneStringListPtr(list *[]string) *[]string {
	if list == nil {
		return nil
	}
	cloned := slices.Clone(*list)
	return &cloned
}

// AsManifest converts to the manifest vocabulary that validation and policy
// merging share, so policy semantics live in one place.
func (p SandboxPolicy) AsManifest() *manifest.SandboxPolicy {
	return &manifest.SandboxPolicy{
		Boundary: p.Boundary, Home: p.Home, Hide: p.Hide, Persist: p.Persist,
		Features: p.Features, FS: p.FS, Net: p.Net, Env: p.Env,
	}
}

// Catalog is one catalog bunny reads manifests from: a name plus exactly one of
// Local, a checkout, or Remote, an HTTP catalog. The name identifies it in
// state, in `bunny doctor`, in `--catalog`, and names its cache directory.
type Catalog struct {
	Name   string `yaml:"name"`
	Local  string `yaml:"local,omitempty"`
	Remote string `yaml:"remote,omitempty"`
}

// DefaultCatalog names the public catalog, the one entry in the chain when the
// config lists none.
const DefaultCatalog = "bunny"

// IsLocal reports whether the catalog is a checkout rather than an HTTP catalog.
func (c Catalog) IsLocal() bool { return c.Local != "" }

// ResolveCatalogs returns the catalogs to consult, highest priority first. With
// none configured the chain is the public catalog alone: every catalog bunny
// reads is one the config named, and a checkout is a catalog like any other.
func (c *Config) ResolveCatalogs() []Catalog {
	if c != nil && len(c.Catalogs) > 0 {
		return slices.Clone(c.Catalogs)
	}
	return []Catalog{{Name: DefaultCatalog, Remote: catalog.DefaultRemoteURL}}
}

// Load reads path. A missing file is not an error: it yields an empty config,
// which is the same thing as "isolate nothing, use the default catalog".
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &Config{}, nil
		}
		return nil, err
	}
	cfg := &Config{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return cfg, nil // empty or comment-only config is valid
		}
		return nil, fmt.Errorf("parse user config: %w", err)
	}
	// A trailing "---" is not a second document; reject only a real one.
	for {
		var extra any
		err := dec.Decode(&extra)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse user config trailer: %w", err)
		}
		if extra != nil {
			return nil, fmt.Errorf("parse user config: multiple YAML documents are not allowed")
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate rejects env entries that could not be safely exported.
func (c *Config) Validate() error {
	for _, key := range slices.Sorted(maps.Keys(c.Env)) {
		if err := manifest.ValidateEnv("env."+key, c.Env[key]); err != nil {
			return err
		}
	}
	if err := c.validateCatalogs(); err != nil {
		return err
	}
	if err := c.validateLinks(); err != nil {
		return err
	}
	if err := c.validateDirs(); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(c.Sandbox.Profiles)) {
		if err := manifest.ValidateID(name); err != nil {
			return fmt.Errorf("sandbox.profiles.%s: %w", name, err)
		}
		if _, reserved := builtinSandboxProfiles[name]; reserved {
			return fmt.Errorf("sandbox.profiles.%s: built-in profile name is reserved", name)
		}
		if err := validateSandboxPolicy("sandbox.profiles."+name, c.Sandbox.Profiles[name]); err != nil {
			return err
		}
	}
	for _, id := range slices.Sorted(maps.Keys(c.Sandbox.Packages)) {
		if err := manifest.ValidateID(id); err != nil {
			return fmt.Errorf("sandbox.packages.%s: %w", id, err)
		}
		pkg := c.Sandbox.Packages[id]
		if pkg.Profile != "" {
			if _, ok := c.SandboxProfile(pkg.Profile); !ok {
				return fmt.Errorf("sandbox.packages.%s.profile: unknown profile %q", id, pkg.Profile)
			}
		}
		if err := validateSandboxPolicy("sandbox.packages."+id, pkg.SandboxPolicy); err != nil {
			return err
		}
	}
	return nil
}

// validateCatalogs holds every catalog to a name and exactly one location, and
// resolves checkout paths.
func (c *Config) validateCatalogs() error {
	seen := make(map[string]bool, len(c.Catalogs))
	for i := range c.Catalogs {
		cat := &c.Catalogs[i]
		if cat.Name == "" {
			return fmt.Errorf("catalogs[%d].name: required", i)
		}
		// The name identifies the catalog in state, and becomes a directory name
		// under the cache, so it is held to the same shape as a package id.
		if err := manifest.ValidateID(cat.Name); err != nil {
			return fmt.Errorf("catalogs[%d].name: %w", i, err)
		}
		if seen[cat.Name] {
			return fmt.Errorf("catalogs[%d].name: duplicate catalog %q", i, cat.Name)
		}
		seen[cat.Name] = true
		switch {
		case cat.Local != "" && cat.Remote != "":
			return fmt.Errorf("catalogs.%s: set local or remote, not both", cat.Name)
		case cat.Local == "" && cat.Remote == "":
			return fmt.Errorf("catalogs.%s: needs local or remote", cat.Name)
		}
		if cat.Local != "" {
			local, err := absPath("catalogs."+cat.Name+".local", cat.Local)
			if err != nil {
				return err
			}
			cat.Local = local
		}
	}
	return nil
}

// validateLinks holds each link to a package id and an absolute path of its
// own, and resolves ~/.
func (c *Config) validateLinks() error {
	seen := make(map[string]string, len(c.Links))
	for _, id := range slices.Sorted(maps.Keys(c.Links)) {
		if err := manifest.ValidateID(id); err != nil {
			return fmt.Errorf("links.%s: %w", id, err)
		}
		path, err := absPath("links."+id, c.Links[id])
		if err != nil {
			return err
		}
		if other, dup := seen[path]; dup {
			return fmt.Errorf("links.%s: %s is already the link for %s", id, path, other)
		}
		seen[path] = id
		c.Links[id] = path
	}
	return nil
}

// ValidateLinks rejects configured links whose path lies inside Bunny's own
// root. The config loader does not know which root is active; callers that do
// invoke this before mutating anything.
func (c *Config) ValidateLinks(p *paths.Paths) error {
	for _, id := range slices.Sorted(maps.Keys(c.Links)) {
		if p.Contains(c.Links[id]) {
			return fmt.Errorf("links.%s: %s is inside bunny's root %s", id, c.Links[id], p.Root)
		}
	}
	return nil
}

// dirRoots are the placeholders a dirs entry may start at: each expands to an
// absolute path at launch.
var dirRoots = []string{"{app}", "{bin}", "{data}", "{home}", "{share}"}

var placeholderPattern = regexp.MustCompile(`\{[^{}]*\}`)

// validateDirs holds each dirs entry to an absolute path, ~/, or a leading
// path placeholder, so a typo cannot create directories relative to wherever
// a launch happens to run.
func (c *Config) validateDirs() error {
	for _, key := range slices.Sorted(maps.Keys(c.Dirs)) {
		for i, dir := range c.Dirs[key] {
			field := fmt.Sprintf("dirs.%s[%d]", key, i)
			for _, ph := range placeholderPattern.FindAllString(dir, -1) {
				if !slices.Contains(dirRoots, ph) && ph != "{id}" && ph != "{version}" {
					return fmt.Errorf("%s: unknown placeholder %s", field, ph)
				}
			}
			if slices.ContainsFunc(dirRoots, func(root string) bool { return strings.HasPrefix(dir, root) }) {
				continue
			}
			path, err := absPath(field, dir)
			if err != nil {
				return fmt.Errorf("%w (or start with one of %s)", err, strings.Join(dirRoots, ", "))
			}
			c.Dirs[key][i] = path
		}
	}
	return nil
}

func validateSandboxPolicy(field string, policy SandboxPolicy) error {
	return manifest.ValidateSandboxPolicy(field, policy.AsManifest())
}

// absPath expands a leading ~/ and requires the result to be absolute, so a
// config path is never resolved against whatever directory bunny was run from.
func absPath(field, value string) (string, error) {
	expanded, err := expandHome(value)
	if err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	if !filepath.IsAbs(expanded) {
		return "", fmt.Errorf("%s: must be an absolute path or start with ~/, got %q", field, value)
	}
	return filepath.Clean(expanded), nil
}

// expandHome resolves a leading ~/ against the user's home directory. Only the
// leading form is supported: "~other/dir" is not a path bunny should guess at.
func expandHome(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expand ~: %w", err)
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}

// keysFor returns the config keys that apply to a package, least specific
// first, so a later overlay wins: "*", then the capability, then the id.
func keysFor(id, capability string) []string {
	keys := []string{Wildcard}
	if capability != "" && capability != id {
		keys = append(keys, capability)
	}
	if id != "" {
		keys = append(keys, id)
	}
	return keys
}

// OverlayEnv returns base with the user's configured entries layered on top,
// as a fresh map. Nil-safe. Placeholders are left unexpanded: the caller owns
// the vars map.
func (c *Config) OverlayEnv(base map[string]string, id, capability string) map[string]string {
	merged := maps.Clone(base)
	if merged == nil {
		merged = make(map[string]string)
	}
	if c == nil {
		return merged
	}
	for _, key := range keysFor(id, capability) {
		for name, value := range c.Env[key] {
			merged[name] = value
		}
	}
	return merged
}

// DirsFor returns the directories configured for a package, in the same
// least-specific-first order. Nil-safe.
func (c *Config) DirsFor(id, capability string) []string {
	if c == nil {
		return nil
	}
	var out []string
	for _, key := range keysFor(id, capability) {
		out = append(out, c.Dirs[key]...)
	}
	return out
}
