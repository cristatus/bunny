package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cristatus/bunny/internal/catalog"
	"github.com/cristatus/bunny/internal/config"
	"github.com/cristatus/bunny/internal/installer"
	"github.com/cristatus/bunny/internal/manifest"
	"github.com/cristatus/bunny/internal/paths"
	"github.com/cristatus/bunny/internal/state"
	"github.com/cristatus/bunny/internal/ui"
)

func TestInstallSummarySingular(t *testing.T) {
	var b bytes.Buffer
	p := ui.NewWithColor(&b, false)
	got := installSummary(p, "installed", 1, 0, 3100*time.Millisecond)
	if !strings.Contains(got, "installed 1 package in 3.1s") {
		t.Fatalf("summary = %q", got)
	}
}

func TestInstallSummaryWithFailures(t *testing.T) {
	var b bytes.Buffer
	p := ui.NewWithColor(&b, false)
	got := installSummary(p, "installed", 2, 1, 5*time.Second)
	if !strings.Contains(got, "installed 2 packages") || !strings.Contains(got, "1 failed") {
		t.Fatalf("summary = %q", got)
	}
}

// Removing a JDK whose manifest cache and catalog entry are gone still
// regenerates consumer toolchain files (clearing the deleted JDK).
func TestUninstallRegeneratesToolchainsWhenManifestMissing(t *testing.T) {
	root := t.TempDir()
	p := paths.At(root)
	st := state.Empty()
	st.SetInstalled("jdk-21", "21.0.11+10", "jdk", "sdk")
	st.SetInstalled("gradle", "9.0.0", "", "cli")
	checkout := t.TempDir()
	gdir := filepath.Join(checkout, catalog.PackagesDir, "gradle")
	if err := os.MkdirAll(gdir, 0755); err != nil {
		t.Fatal(err)
	}
	gradleYAML := `id: gradle
name: Gradle
version: "9.0.0"
toolchains: maven
sources:
  - {url: "https://example.com/gradle.tar.gz", sha256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
bin:
  - {name: gradle, path: "{app}/bin/gradle"}
`
	if err := os.WriteFile(filepath.Join(gdir, "manifest.yaml"), []byte(gradleYAML), 0644); err != nil {
		t.Fatal(err)
	}
	cat := catalog.NewLocal(checkout)
	cacheManifest(t, p.ManifestFile("gradle"), &manifest.Manifest{
		ID: "gradle", Name: "Gradle", Version: "9.0.0", Toolchains: "maven",
		Sources: []manifest.Source{{URL: "https://example.com/gradle.tar.gz", SHA256: strings.Repeat("a", 64)}},
		Bin:     []manifest.Binary{{Name: "gradle", Path: "{app}/bin/gradle"}},
	})
	if err := st.Save(p.StateFile()); err != nil {
		t.Fatal(err)
	}
	a := &App{Paths: p, State: st, Catalog: cat, Config: &config.Config{}}
	a.Paths = p.WithKinds(func(id string) string { return a.State.KindOf(id) })
	a.Installer = installer.New(a.Paths, cat, st)

	if err := (&UninstallCmd{IDs: []string{"jdk-21"}}).Run(a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(p.AppData("gradle"), "toolchains.xml")); err != nil {
		t.Errorf("toolchains were not regenerated after uninstalling the JDK: %v", err)
	}
}
