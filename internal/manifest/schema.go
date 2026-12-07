// Package manifest defines the YAML schema bunny consumes for each package
// in the catalog: identity, sources, install steps, run-time portability
// injection, and desktop integration.
//
// The schema is intentionally concrete — env and args are separate
// blocks rather than wrappers around a generic "redirect" type, so the
// reader sees what each block does at a glance.
package manifest

import (
	"fmt"
	"slices"

	"gopkg.in/yaml.v3"
)

// Manifest is one package's full descriptor.
type Manifest struct {
	// --- Identity ---
	ID          string `yaml:"id"`
	Name        string `yaml:"name"`
	Description string `yaml:"description,omitempty"`
	Version     string `yaml:"version"`
	// Tags describe what a package is, for search and filtering. The valid
	// vocabulary is the catalog's to define; bunny only checks the shape.
	Tags []string `yaml:"tags,omitempty"`
	// Kind selects which install root the package lands in: "sdk" for anything
	// another tool may need a path to (JDKs, Node, Maven, Gradle), "app" for
	// GUI applications, "cli" for plain commands. It is deliberately separate
	// from the catalog's own layout, which each index entry records as a path:
	// where a manifest sits in the repo should not dictate where the package
	// lands on disk. Defaults to KindCLI when unset.
	Kind     string `yaml:"kind,omitempty"`
	Homepage string `yaml:"homepage,omitempty"`
	License  string `yaml:"license,omitempty"`

	// --- Capability / dependencies ---
	// Provides marks a "virtual capability" so multiple packages can implement
	// the same SDK (e.g. node-22 and node-24 both `provides: node`). The
	// active provider is set by `bunny use`.
	Provides string `yaml:"provides,omitempty"`
	// Requires lists capability names (or specific package IDs) this package
	// depends on at run time. Their `env:` blocks are merged into this
	// package's env when its binary launches.
	Requires []string `yaml:"requires,omitempty"`
	// Toolchains, when set ("gradle" or "maven"), marks this package as a
	// consumer of JDK toolchains: bunny generates the matching build-tool
	// config listing every installed `provides: jdk` package, so a build can
	// resolve its compile/test JDK independently of the tool's runtime JDK.
	Toolchains string `yaml:"toolchains,omitempty"`

	// --- Install ---
	Sources []Source `yaml:"sources"`
	Prepare []string `yaml:"prepare,omitempty"`
	// Dirs are mkdir'd at install time, host paths (typically using {data}).
	Dirs []string `yaml:"dirs,omitempty"`
	// GlobalBins lists directories (under {data}) where this package's package
	// manager drops runtime-installed global executables (e.g. npm -g). `bunny
	// reshim` scans these to expose those executables as shims.
	GlobalBins []string `yaml:"global-bins,omitempty"`

	// --- Run-time portability injection ---
	// Bin lists the runnable binaries this package exposes as shims.
	Bin []Binary `yaml:"bin"`
	// Env is set in the binary's environment on launch.
	Env map[string]string `yaml:"env,omitempty"`
	// --- Desktop integration ---
	Desktop     []DesktopEntry `yaml:"desktop,omitempty"`
	Icons       []Icon         `yaml:"icons,omitempty"`
	Completions *Completions   `yaml:"completions,omitempty"`
	// Man lists man pages this package installs. Most entries name one file,
	// e.g. "{app}/share/man/man1/foo.1" or "{app}/share/man/man1/foo.1.gz";
	// its section (man1, man3, ...) is read from its own filename rather than
	// declared separately, since that is already how the file has to be named
	// for `man` itself to accept it. An entry may instead name a directory
	// (e.g. "{app}/share/man/man1") to install every page inside it, still
	// sectioned by each page's own name — for a tool like `gh` that ships one
	// page per subcommand, listing hundreds individually is not reasonable.
	Man []string `yaml:"man,omitempty"`
}

// SandboxPolicy is the shared shape of one run-time sandbox policy layer:
// the vocabulary a user's profile and package entry are both written in.
// Manifests do not carry one — policy is the user's alone. Hide paths are
// masked and Features toggle optional host integration. Home defaults to
// "isolated", redirecting HOME and XDG state into {data}.
// Boundary selects the trust model: "scoped" (default) keeps the
// high-compatibility read-write host view, "hardened" is the deny-by-default
// allowlist boundary. FS grants and Net policy are shared vocabulary between
// the two, though FS is meaningful only under hardened.
type SandboxPolicy struct {
	Boundary string          `yaml:"boundary,omitempty"` // scoped | hardened
	Home     string          `yaml:"home,omitempty"`     // isolated | shared | ephemeral | clean
	Hide     []string        `yaml:"hide,omitempty"`
	Persist  []string        `yaml:"persist,omitempty"` // home-relative; ephemeral only
	Features map[string]bool `yaml:"features,omitempty"`
	FS       *SandboxFS      `yaml:"fs,omitempty"`
	Net      *SandboxNet     `yaml:"net,omitempty"`
	Env      *SandboxEnv     `yaml:"env,omitempty"`
}

// SandboxEnv is the policy for the host environment the payload inherits.
// The filesystem boundary says nothing about it: a hardened package cannot
// read ~/.aws and is still handed AWS_SECRET_ACCESS_KEY, because bunny builds
// the launch environment from the host's own.
//
// Keep is an allowlist and Hide a denylist, matching how fs grants and hide
// paths already read: a present Keep replaces an inherited one, because
// appending is wrong for permissions, while Hide appends across layers.
// Both name variables, exactly or by a trailing "*" prefix, and both govern
// inherited host variables only — what bunny itself sets for the launch
// (a manifest env:, a dependency's, the redirected HOME) is not host state
// and always applies, or the package could not run.
type SandboxEnv struct {
	Keep *[]string `yaml:"keep,omitempty"` // nil inherits; [] passes nothing through
	Hide []string  `yaml:"hide,omitempty"` // additive across layers
}

// SandboxFS is the hardened boundary's filesystem grant set. The
// pointer-to-slice fields preserve the difference between an absent key
// (inherit) and an explicit empty sequence (grant nothing) through
// profile/package merging; present lists replace inherited ones rather than
// append, because appending is correct for restrictions and wrong for
// permissions.
type SandboxFS struct {
	Read  *[]string `yaml:"read,omitempty"`  // nil inherits; [] grants nothing
	Write *[]string `yaml:"write,omitempty"` // nil inherits; [] grants nothing
	Cwd   string    `yaml:"cwd,omitempty"`   // read | write | hidden
}

// SandboxNet is the three-state network policy. Mode "host" is the host
// namespace verbatim, "private" is an own stack via pasta with inbound denied
// except the listed ports, "none" is an own namespace with no stack. It is
// the only way to express network policy: there is deliberately no
// features.network boolean beside it, since one setting with two spellings
// needs precedence rules for every way the two can disagree.
type SandboxNet struct {
	Mode    string    `yaml:"mode,omitempty"`    // host | private | none
	Inbound *[]string `yaml:"inbound,omitempty"` // nil inherits; [] denies all
	Egress  *[]string `yaml:"egress,omitempty"`  // nil unrestricted/inherits; [] denies all
}

// UnmarshalYAML accepts either the full mapping or a bare mode string, so the
// common on/off case reads `net: none` instead of `net: {mode: none}`. Both
// spell the same field rather than introducing a second one — an invalid mode
// still fails in validateSandboxNet, which reports the whole vocabulary.
func (n *SandboxNet) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		var mode string
		if err := node.Decode(&mode); err != nil {
			return fmt.Errorf("net: must be a mode name or a mapping: %w", err)
		}
		*n = SandboxNet{Mode: mode}
		return nil
	}
	// node.Decode starts a fresh decoder without KnownFields, so check keys
	// here: a misspelled egress would otherwise mean unrestricted egress.
	if node.Kind == yaml.MappingNode {
		for i := 0; i < len(node.Content); i += 2 {
			switch key := node.Content[i].Value; key {
			case "mode", "inbound", "egress":
			default:
				return fmt.Errorf("line %d: field %s not found in type manifest.SandboxNet", node.Content[i].Line, key)
			}
		}
	}
	type rawNet SandboxNet // shed this method, keep the field tags
	var raw rawNet
	if err := node.Decode(&raw); err != nil {
		return err
	}
	*n = SandboxNet(raw)
	return nil
}

// Source describes one downloadable archive or file. Each Source may carry
// its own Update block; Sources[0] is primary and bumps Manifest.Version
// when its upstream tag advances.
type Source struct {
	Name   string        `yaml:"name,omitempty"`
	URL    string        `yaml:"url"`
	File   string        `yaml:"file,omitempty"`
	SHA256 string        `yaml:"sha256,omitempty"`
	SHA512 string        `yaml:"sha512,omitempty"`
	Size   int64         `yaml:"size,omitempty"`
	Update *UpdateConfig `yaml:"update,omitempty"`
}

// Binary is one runnable file the package exposes as a shim.
type Binary struct {
	Name string   `yaml:"name"`
	Path string   `yaml:"path"`
	Args []string `yaml:"args,omitempty"`
}

// Icon is a desktop-environment icon to install.
type Icon struct {
	Src  string `yaml:"src"`
	Name string `yaml:"name"`
	Size string `yaml:"size,omitempty"`
}

// DesktopEntry generates an XDG .desktop file for the package.
type DesktopEntry struct {
	ID             string   `yaml:"id"`
	Name           string   `yaml:"name"`
	GenericName    string   `yaml:"genericName,omitempty"`
	Comment        string   `yaml:"comment,omitempty"`
	Exec           string   `yaml:"exec"`
	Icon           string   `yaml:"icon,omitempty"`
	Type           string   `yaml:"type,omitempty"`
	Categories     []string `yaml:"categories,omitempty"`
	MimeTypes      []string `yaml:"mimeType,omitempty"`
	Keywords       []string `yaml:"keywords,omitempty"`
	Terminal       bool     `yaml:"terminal,omitempty"`
	NoDisplay      bool     `yaml:"noDisplay,omitempty"`
	StartupNotify  *bool    `yaml:"startupNotify,omitempty"`
	StartupWMClass string   `yaml:"startupWMClass,omitempty"`
	Actions        []Action `yaml:"actions,omitempty"`
}

// Action is a secondary launch entry inside a desktop file.
type Action struct {
	ID   string `yaml:"id"`
	Name string `yaml:"name"`
	Exec string `yaml:"exec,omitempty"`
}

// Completions points at shell-completion files inside the installed package.
type Completions struct {
	Bash string `yaml:"bash,omitempty"`
	Zsh  string `yaml:"zsh,omitempty"`
	Fish string `yaml:"fish,omitempty"`
}

// UpdateConfig describes how the checker discovers a new version for one
// source. Per-source rather than per-manifest so a package with several
// download artefacts can poll each independently.
type UpdateConfig struct {
	Type           string `yaml:"type"`
	Repo           string `yaml:"repo,omitempty"`
	Asset          string `yaml:"asset,omitempty"`
	Root           string `yaml:"root,omitempty"`
	Dist           string `yaml:"dist,omitempty"`
	Component      string `yaml:"component,omitempty"`
	PackageName    string `yaml:"package-name,omitempty"`
	URL            string `yaml:"url,omitempty"`
	TagQuery       string `yaml:"tag-query,omitempty"`
	VersionQuery   string `yaml:"version-query,omitempty"`
	URLQuery       string `yaml:"url-query,omitempty"`
	VersionPattern string `yaml:"version-pattern,omitempty"`
	TagPattern     string `yaml:"tag-pattern,omitempty"`
	URLTemplate    string `yaml:"url-template,omitempty"`
	HashURL        string `yaml:"hash-url,omitempty"`
	HashPattern    string `yaml:"hash-pattern,omitempty"`
	HashQuery      string `yaml:"hash-query,omitempty"`
	// Distribution selects the JDK vendor for the foojay checker (e.g. "temurin").
	Distribution string `yaml:"distribution,omitempty"`
}

// Install kinds, each selecting a root directory so a user can move a whole
// class at once: SDKs somewhere an IDE's file picker can reach, say.
const (
	KindApp = "app" // GUI applications
	KindCLI = "cli" // plain commands
	KindSDK = "sdk" // anything another tool may need a path to
)

// Kinds lists every kind, in the order docs and errors present them.
var Kinds = []string{KindApp, KindCLI, KindSDK}

// KnownKind reports whether kind is one bunny recognises. The empty string is
// not: an undeclared kind is resolved by KindOf, not treated as valid input.
func KnownKind(kind string) bool { return slices.Contains(Kinds, kind) }

// KindOf resolves the manifest's kind, inferring an undeclared one rather than
// defaulting it, so a catalog predating the field still puts a GUI application
// somewhere sensible instead of beside ripgrep.
//
// Only app is inferred. A desktop entry means a graphical application and
// nothing else does, so the signal is exact. There is no equivalent for sdk,
// since build tools declare no `provides:`, so anything wanting that root says
// so explicitly.
func (m *Manifest) KindOf() string {
	switch {
	case m.Kind != "":
		return m.Kind
	case len(m.Desktop) > 0:
		return KindApp
	default:
		return KindCLI
	}
}
