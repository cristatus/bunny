package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/charmbracelet/log"

	"github.com/cristatus/bunny/internal/catalog"
	"github.com/cristatus/bunny/internal/config"
	"github.com/cristatus/bunny/internal/manifest"
	"github.com/cristatus/bunny/internal/paths"
	"github.com/cristatus/bunny/internal/state"
	"gopkg.in/yaml.v3"
)

type reportCatalog struct {
	packages  []catalog.PackageInfo
	manifests map[string]*manifest.Manifest
	err       error
}

func (c reportCatalog) List() ([]catalog.PackageInfo, error) { return c.packages, c.err }
func (c reportCatalog) Load(id string) (*manifest.Manifest, error) {
	if c.err != nil {
		return nil, c.err
	}
	m, ok := c.manifests[id]
	if !ok {
		return nil, errors.New("missing")
	}
	return m, nil
}
func (c reportCatalog) LoadFile(string, string) ([]byte, error) { return nil, errors.New("missing") }
func (c reportCatalog) Lookup(id string) (catalog.PackageInfo, error) {
	m, err := c.Load(id)
	if err != nil {
		return catalog.PackageInfo{}, err
	}
	return catalog.InfoOf(m), nil
}

// Without -l the log channel still carries warnings, since several failures
// are reported through it and nowhere else, but that must not read as
// diagnostics: logging() decides whether narration and live progress give way
// to the log.
func TestConfigureLoggingDefaultsToWarnings(t *testing.T) {
	prevLevel, prevDiagnostics := log.GetLevel(), diagnostics
	t.Cleanup(func() {
		log.SetLevel(prevLevel)
		log.SetOutput(os.Stderr)
		diagnostics = prevDiagnostics
	})

	if err := configureLogging(""); err != nil {
		t.Fatal(err)
	}
	if log.GetLevel() != log.WarnLevel || logging() {
		t.Errorf("default: level %v, logging %v; want warn and no diagnostics", log.GetLevel(), logging())
	}
	if err := configureLogging("debug"); err != nil {
		t.Fatal(err)
	}
	if log.GetLevel() != log.DebugLevel || !logging() {
		t.Errorf("-l debug: level %v, logging %v; want debug with diagnostics", log.GetLevel(), logging())
	}
	// -l warn only chooses which problems print; it must not hide progress.
	if err := configureLogging("warn"); err != nil {
		t.Fatal(err)
	}
	if log.GetLevel() != log.WarnLevel || logging() {
		t.Errorf("-l warn: level %v, logging %v; want warn without diagnostics", log.GetLevel(), logging())
	}
	if err := configureLogging("loud"); err == nil {
		t.Error("an unknown level must be refused")
	}
}

func TestFindGlobalExe(t *testing.T) {
	root := t.TempDir()
	a := &App{Paths: paths.At(root), State: state.Empty()}
	m := &manifest.Manifest{ID: "node-24", Version: "24.0.0", GlobalBins: []string{"{data}/npm-global/bin"}}

	binDir := filepath.Join(root, "data", "node-24", "npm-global", "bin")
	os.MkdirAll(binDir, 0755)
	os.WriteFile(filepath.Join(binDir, "tsc"), []byte("#!/bin/sh\n"), 0755)

	exe, err := a.findGlobalExe(m, "node-24", "tsc")
	if err != nil {
		t.Fatal(err)
	}
	if exe != filepath.Join(binDir, "tsc") {
		t.Errorf("exe = %q", exe)
	}

	if _, err := a.findGlobalExe(m, "node-24", "missing"); err == nil {
		t.Error("expected error for missing tool")
	}
}

func TestReshimCapabilities(t *testing.T) {
	root := t.TempDir()
	a := &App{Paths: paths.At(root), State: state.Empty()}

	// Install-like setup: node-24 provides node, declares global-bins, and has
	// a globally-installed tsc. Cache its manifest so loadInstalledManifest finds it.
	a.State.SetInstalled("node-24", "24.0.0", "node", "")
	a.State.SetCommand("node", "node-24") // protected SDK shim
	m := &manifest.Manifest{ID: "node-24", Name: "Node", Version: "24.0.0", Provides: "node",
		Sources:    []manifest.Source{{URL: "https://example.com/x", SHA256: strings.Repeat("a", 64)}},
		Bin:        []manifest.Binary{{Name: "node", Path: "{app}/bin/node"}},
		GlobalBins: []string{"{data}/npm-global/bin"}}
	cacheManifest(t, a.Paths.ManifestFile("node-24"), m)

	binDir := filepath.Join(root, "data", "node-24", "npm-global", "bin")
	os.MkdirAll(binDir, 0755)
	os.WriteFile(filepath.Join(binDir, "tsc"), []byte("#!/bin/sh\n"), 0755)
	os.MkdirAll(a.Paths.Bin(), 0755)
	os.WriteFile(a.Paths.BunnyBinary(), []byte("#!/bin/sh\n"), 0755)

	added, removed, err := a.reshimCapabilities("node")
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != 1 || added[0] != "tsc" {
		t.Errorf("added = %v, want [tsc]", added)
	}
	if len(removed) != 0 {
		t.Errorf("removed = %v", removed)
	}
	if _, ok := a.State.GlobalCommandCapability("tsc"); !ok {
		t.Error("tsc not registered in state")
	}
	if _, err := os.Lstat(a.Paths.Shim("tsc")); err != nil {
		t.Errorf("tsc shim not created: %v", err)
	}
	if _, ok := a.State.GlobalCommandCapability("node"); ok {
		t.Error("protected SDK command 'node' must not be registered as global")
	}
}

func TestReshimPrunesWhenToolGone(t *testing.T) {
	root := t.TempDir()
	a := &App{Paths: paths.At(root), State: state.Empty()}
	a.State.SetInstalled("node-24", "24.0.0", "node", "")
	m := &manifest.Manifest{ID: "node-24", Name: "Node", Version: "24.0.0", Provides: "node",
		Sources:    []manifest.Source{{URL: "https://example.com/x", SHA256: strings.Repeat("a", 64)}},
		Bin:        []manifest.Binary{{Name: "node", Path: "{app}/bin/node"}},
		GlobalBins: []string{"{data}/npm-global/bin"}}
	cacheManifest(t, a.Paths.ManifestFile("node-24"), m)
	os.MkdirAll(a.Paths.Bin(), 0755)
	os.WriteFile(a.Paths.BunnyBinary(), []byte("#!/bin/sh\n"), 0755)

	// tsc is registered but no longer exists on disk (uninstalled via npm -g).
	a.State.SetGlobalCommand("tsc", "node")
	os.Symlink(a.Paths.BunnyBinary(), a.Paths.Shim("tsc"))

	_, removed, err := a.reshimCapabilities("node")
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != "tsc" {
		t.Errorf("removed = %v, want [tsc]", removed)
	}
	if _, ok := a.State.GlobalCommandCapability("tsc"); ok {
		t.Error("tsc should be unregistered")
	}
	if _, err := os.Lstat(a.Paths.Shim("tsc")); !os.IsNotExist(err) {
		t.Error("tsc shim should be removed")
	}
}

// A global command a package has since claimed (npm's pnpm, then the pnpm
// package) leaves the registry, but the shim now serves the package.
func TestReshimKeepsShimOfCommandAPackageOwns(t *testing.T) {
	root := t.TempDir()
	a := &App{Paths: paths.At(root), State: state.Empty()}
	a.State.SetInstalled("node-24", "24.0.0", "node", "")
	m := &manifest.Manifest{ID: "node-24", Name: "Node", Version: "24.0.0", Provides: "node",
		Sources:    []manifest.Source{{URL: "https://example.com/x", SHA256: strings.Repeat("a", 64)}},
		Bin:        []manifest.Binary{{Name: "node", Path: "{app}/bin/node"}},
		GlobalBins: []string{"{data}/npm-global/bin"}}
	cacheManifest(t, a.Paths.ManifestFile("node-24"), m)
	os.MkdirAll(a.Paths.Bin(), 0755)
	os.WriteFile(a.Paths.BunnyBinary(), []byte("#!/bin/sh\n"), 0755)

	a.State.SetGlobalCommand("pnpm", "node")
	a.State.SetInstalled("pnpm", "10.0.0", "", "")
	cacheManifest(t, a.Paths.ManifestFile("pnpm"), &manifest.Manifest{ID: "pnpm", Name: "pnpm", Version: "10.0.0",
		Sources: []manifest.Source{{URL: "https://example.com/p", SHA256: strings.Repeat("b", 64)}},
		Bin:     []manifest.Binary{{Name: "pnpm", Path: "{app}/pnpm"}}})
	a.State.SetCommand("pnpm", "pnpm")
	os.Symlink(a.Paths.BunnyBinary(), a.Paths.Shim("pnpm"))

	if _, _, err := a.reshimCapabilities(""); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.State.GlobalCommandCapability("pnpm"); ok {
		t.Error("pnpm should leave the global registry")
	}
	if _, err := os.Lstat(a.Paths.Shim("pnpm")); err != nil {
		t.Errorf("the pnpm package's shim must stay: %v", err)
	}
}

func TestReshimNeverReplacesBunnyExecutable(t *testing.T) {
	root := t.TempDir()
	a := &App{Paths: paths.At(root), State: state.Empty()}
	a.State.SetInstalled("node-24", "24.0.0", "node", "")
	m := &manifest.Manifest{ID: "node-24", Name: "Node", Version: "24.0.0", Provides: "node",
		Sources:    []manifest.Source{{URL: "https://example.com/x", SHA256: strings.Repeat("a", 64)}},
		Bin:        []manifest.Binary{{Name: "node", Path: "{app}/bin/node"}},
		GlobalBins: []string{"{data}/npm-global/bin"}}
	cacheManifest(t, a.Paths.ManifestFile("node-24"), m)
	globalBin := filepath.Join(root, "data", "node-24", "npm-global", "bin")
	os.MkdirAll(globalBin, 0755)
	os.WriteFile(filepath.Join(globalBin, "bunny"), []byte("global tool"), 0755)
	os.MkdirAll(a.Paths.Bin(), 0755)
	os.WriteFile(a.Paths.BunnyBinary(), []byte("real bunny"), 0755)

	if _, _, err := a.reshimCapabilities("node"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(a.Paths.BunnyBinary())
	if err != nil || string(data) != "real bunny" {
		t.Fatalf("bunny executable changed: %q, %v", data, err)
	}
	if _, ok := a.State.GlobalCommandCapability("bunny"); ok {
		t.Fatal("reserved bunny command was registered")
	}
}

func TestCheckUpdatesComparesToCatalog(t *testing.T) {
	// update compares installed versions to the catalog (no upstream source
	// checks — that's `dev update`'s job), so a differing catalog version is an
	// update and a matching one is not.
	st := state.Empty()
	st.SetInstalled("tool", "1.0", "", "")
	st.SetInstalled("other", "2.0", "", "")
	cat := reportCatalog{packages: []catalog.PackageInfo{
		{ID: "tool", Version: "1.1"},        // catalog moved on → update
		{ID: "other", Version: "2.0"},       // same version → no update
		{ID: "uninstalled", Version: "3.0"}, // not installed → ignored
	}}
	a := &App{State: st, Catalog: cat}

	report, err := a.checkUpdates(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if report.Err() != nil {
		t.Fatalf("no source-check failures expected: %v", report.Err())
	}
	if len(report.Results) != 1 || report.Results[0].ID != "tool" {
		t.Fatalf("want exactly one update (tool), got %+v", report.Results)
	}
	if r := report.Results[0]; r.CurrentVersion != "1.0" || r.LatestVersion != "1.1" {
		t.Fatalf("versions wrong: %+v", r)
	}
}

func TestRegenerateToolchains(t *testing.T) {
	root := t.TempDir()
	a := &App{Paths: paths.At(root), State: state.Empty()}

	addJDK := func(id, ver string) {
		a.State.SetInstalled(id, ver, "jdk", "")
		cacheManifest(t, a.Paths.ManifestFile(id), &manifest.Manifest{
			ID: id, Name: id, Version: ver, Provides: "jdk",
			Sources: []manifest.Source{{URL: "https://example.com/" + id, SHA256: strings.Repeat("a", 64)}},
			Bin:     []manifest.Binary{{Name: "java", Path: "{app}/bin/java"}},
		})
	}
	addJDK("jdk-21", "21.0.11+10")
	addJDK("jdk-25", "25.0.3+9")

	a.State.SetInstalled("gradle", "9.0.0", "", "")
	cacheManifest(t, a.Paths.ManifestFile("gradle"), &manifest.Manifest{
		ID: "gradle", Name: "Gradle", Version: "9.0.0", Toolchains: "gradle",
		Sources: []manifest.Source{{URL: "https://example.com/gradle", SHA256: strings.Repeat("a", 64)}},
		Bin:     []manifest.Binary{{Name: "gradle", Path: "{app}/bin/gradle"}},
		Env:     map[string]string{"GRADLE_USER_HOME": "{data}/gradle"},
	})
	a.State.SetInstalled("maven", "3.9.0", "", "")
	cacheManifest(t, a.Paths.ManifestFile("maven"), &manifest.Manifest{
		ID: "maven", Name: "Maven", Version: "3.9.0", Toolchains: "maven",
		Sources: []manifest.Source{{URL: "https://example.com/maven", SHA256: strings.Repeat("a", 64)}},
		Bin:     []manifest.Binary{{Name: "mvn", Path: "{app}/bin/mvn"}},
	})

	if _, consumers, err := a.regenerateToolchains(); err != nil || consumers != 2 {
		t.Fatalf("regenerateToolchains: %d consumers, %v; want gradle and maven written", consumers, err)
	}

	gp, err := os.ReadFile(filepath.Join(root, "data", "gradle", "gradle", "gradle.properties"))
	if err != nil {
		t.Fatalf("gradle.properties: %v", err)
	}
	for _, want := range []string{
		filepath.Join(root, "cli", "jdk-21"),
		filepath.Join(root, "cli", "jdk-25"),
		"auto-download=false",
	} {
		if !strings.Contains(string(gp), want) {
			t.Errorf("gradle.properties missing %q:\n%s", want, gp)
		}
	}

	tx, err := os.ReadFile(filepath.Join(root, "data", "maven", "toolchains.xml"))
	if err != nil {
		t.Fatalf("toolchains.xml: %v", err)
	}
	for _, want := range []string{"<version>21</version>", "<version>25</version>", filepath.Join(root, "cli", "jdk-21")} {
		if !strings.Contains(string(tx), want) {
			t.Errorf("toolchains.xml missing %q:\n%s", want, tx)
		}
	}
}

// cacheManifest writes m to path as YAML (mirrors the installer's manifest cache).
func cacheManifest(t *testing.T, path string, m *manifest.Manifest) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0755)
	data, err := yaml.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
}

func TestRequireInCatalogSuggests(t *testing.T) {
	pkgs := []catalog.PackageInfo{{ID: "jdk-21"}, {ID: "jdk-25"}, {ID: "maven"}}
	err := requireInCatalog("jdk-2", pkgs)
	if err == nil || !strings.Contains(err.Error(), `did you mean "jdk-21"`) {
		t.Fatalf("err = %v, want suggestion of jdk-21", err)
	}
}

func TestRequireInCatalogHit(t *testing.T) {
	pkgs := []catalog.PackageInfo{{ID: "maven"}}
	if err := requireInCatalog("maven", pkgs); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
}

// A target that names neither an installed package nor a capability reshim
// can act on is a typo: it used to print "reshimmed: 0 added, 0 removed".
func TestReshimRefusesAnUnknownTarget(t *testing.T) {
	root := t.TempDir()
	a := &App{Paths: paths.At(root), State: state.Empty()}
	a.State.SetInstalled("node-24", "24.0.0", "node", "")
	cacheManifest(t, a.Paths.ManifestFile("node-24"), &manifest.Manifest{
		ID: "node-24", Name: "Node", Version: "24.0.0", Provides: "node",
		Sources: []manifest.Source{{URL: "https://example.com/x", SHA256: strings.Repeat("a", 64)}},
		Bin:     []manifest.Binary{{Name: "node", Path: "{app}/bin/node"}},
	})
	os.MkdirAll(a.Paths.Bin(), 0755)
	os.WriteFile(a.Paths.BunnyBinary(), []byte("#!/bin/sh\n"), 0755)
	a.State.SetGlobalCommand("tsc", "deno") // left by a provider since removed
	for _, capability := range []string{"node", "deno"} {
		if !a.knownCapability(capability) {
			t.Errorf("%s: a provided capability, or one with recorded global shims, is a valid target", capability)
		}
	}

	// Run reloads state under the mutation lock, so it has to be on disk.
	if err := os.MkdirAll(filepath.Dir(a.Paths.StateFile()), 0755); err != nil {
		t.Fatal(err)
	}
	if err := a.State.Save(a.Paths.StateFile()); err != nil {
		t.Fatal(err)
	}
	if err := (&ReshimCmd{Target: "nod"}).Run(a); err == nil || !strings.Contains(err.Error(), `"nod" is neither`) {
		t.Errorf("reshim nod: got %v, want it refused as an unknown target", err)
	}
}

// With no Gradle or Maven package installed there is no config to write, and
// `bunny toolchains` used to announce it had regenerated one anyway.
func TestToolchainsSaysWhenThereIsNothingToConfigure(t *testing.T) {
	root := t.TempDir()
	a := &App{Paths: paths.At(root), State: state.Empty()}
	a.State.SetInstalled("jdk-21", "21.0.11+10", "jdk", "")
	cacheManifest(t, a.Paths.ManifestFile("jdk-21"), &manifest.Manifest{
		ID: "jdk-21", Name: "JDK", Version: "21.0.11+10", Provides: "jdk",
		Sources: []manifest.Source{{URL: "https://example.com/jdk", SHA256: strings.Repeat("a", 64)}},
		Bin:     []manifest.Binary{{Name: "java", Path: "{app}/bin/java"}},
	})

	jdks, consumers, err := a.regenerateToolchains()
	if err != nil {
		t.Fatal(err)
	}
	if jdks != 1 || consumers != 0 {
		t.Errorf("regenerateToolchains = %d JDKs, %d consumers; want 1 and 0", jdks, consumers)
	}
}

// A scoped reshim (bunny use, reshim <capability>, an uninstall) sees only
// its own capability's providers. A global command another capability owns
// used to be reassigned silently, and flipped back on the next full reshim.
func TestScopedReshimKeepsAnotherCapabilitysGlobalCommand(t *testing.T) {
	root := t.TempDir()
	a := &App{Paths: paths.At(root), State: state.Empty()}
	a.State.SetInstalled("node-24", "24.0.0", "node", "")
	cacheManifest(t, a.Paths.ManifestFile("node-24"), &manifest.Manifest{ID: "node-24", Name: "Node", Version: "24.0.0", Provides: "node",
		Sources:    []manifest.Source{{URL: "https://example.com/x", SHA256: strings.Repeat("a", 64)}},
		Bin:        []manifest.Binary{{Name: "node", Path: "{app}/bin/node"}},
		GlobalBins: []string{"{data}/npm-global/bin"}})
	binDir := filepath.Join(root, "data", "node-24", "npm-global", "bin")
	os.MkdirAll(binDir, 0755)
	os.WriteFile(filepath.Join(binDir, "foo"), []byte("#!/bin/sh\n"), 0755)
	os.MkdirAll(a.Paths.Bin(), 0755)
	os.WriteFile(a.Paths.BunnyBinary(), []byte("#!/bin/sh\n"), 0755)
	a.State.SetGlobalCommand("foo", "jdk")
	os.Symlink(a.Paths.BunnyBinary(), a.Paths.Shim("foo"))
	var logged bytes.Buffer
	prevLevel := log.GetLevel()
	log.SetOutput(&logged)
	log.SetLevel(log.WarnLevel)
	t.Cleanup(func() { log.SetOutput(os.Stderr); log.SetLevel(prevLevel) })

	added, _, err := a.reshimCapabilities("node")
	if err != nil {
		t.Fatal(err)
	}
	if owner, _ := a.State.GlobalCommandCapability("foo"); owner != "jdk" || slices.Contains(added, "foo") {
		t.Errorf("foo now owned by %q (added %v); want it left with jdk", owner, added)
	}
	// Kept, but not silently: the skipped claim is a conflict like any other.
	if !strings.Contains(logged.String(), "Global command conflict") || !strings.Contains(logged.String(), "skipped=node") {
		t.Errorf("the skipped claim must be reported as a conflict, logged %q", logged.String())
	}
}

// bunny run hands the terminal's signals to the package: the interrupt
// handler every other command runs under would end a supervised launch on a
// second Ctrl+C. The check keys off kong's command path, so it is tested
// against real parses rather than a hand-written string.
func TestOnlyRunSkipsTheInterruptHandler(t *testing.T) {
	var cli CLI
	parser, err := kong.New(&cli, kong.Name("bunny"), kong.Vars{"version": "test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		run  bool
	}{
		{[]string{"run", "node", "--", "x.js"}, true},
		{[]string{"run", "--sandbox", "node"}, true},
		{[]string{"install", "rg"}, false},
		{[]string{"update", "--apply"}, false},
	} {
		ctx, err := parser.Parse(c.args)
		if err != nil {
			t.Fatal(err)
		}
		if got := isRunCommand(ctx.Command()); got != c.run {
			t.Errorf("%v (%q): isRunCommand = %v, want %v", c.args, ctx.Command(), got, c.run)
		}
	}
}

// A command that waited on the mutation lock must recover an interrupted
// install before touching state itself; App.New only checks before locking.
func TestWithMutationRecoversPendingInstall(t *testing.T) {
	root := t.TempDir()
	p := paths.At(root)
	if err := os.MkdirAll(p.State(), 0755); err != nil {
		t.Fatal(err)
	}
	st := state.Empty()
	if err := st.Save(p.StateFile()); err != nil {
		t.Fatal(err)
	}
	stateBefore, err := os.ReadFile(p.StateFile())
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(p.StagingDir("probe"), "build")
	if err := os.MkdirAll(work, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "leftover"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	tx := map[string]any{
		"ID":          "probe",
		"FinalDir":    p.AppDir("probe"),
		"StoreDir":    p.VersionDir("probe", "1.0"),
		"WorkDir":     work,
		"NewVersion":  "1.0",
		"StateBefore": stateBefore,
		"Link":        map[string]any{"Path": p.AppDir("probe"), "Kind": "missing"},
		"Manifest":    map[string]any{"Path": p.ManifestFile("probe"), "Kind": "missing"},
	}
	data, err := json.Marshal(tx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.TransactionFile(), data, 0600); err != nil {
		t.Fatal(err)
	}
	a := &App{Paths: p, State: state.Empty(), Config: &config.Config{}}
	if err := a.withMutation(context.Background(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(p.TransactionFile()); !os.IsNotExist(err) {
		t.Errorf("transaction not recovered under the lock: %v", err)
	}
	if _, err := os.Lstat(work); !os.IsNotExist(err) {
		t.Errorf("staging work dir not cleared under the lock: %v", err)
	}
}
