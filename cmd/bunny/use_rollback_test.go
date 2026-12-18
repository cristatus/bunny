package main

import (
	"os"
	"testing"

	"github.com/cristatus/bunny/internal/manifest"
	"github.com/cristatus/bunny/internal/paths"
	"github.com/cristatus/bunny/internal/shim"
	"github.com/cristatus/bunny/internal/state"
)

// A failed provider switch must leave a pre-existing global-command shim in
// place even when the new provider also declares that command name.
func TestProviderRollbackPreservesGlobalShim(t *testing.T) {
	p := paths.At(t.TempDir())
	if err := os.MkdirAll(p.Bin(), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.BunnyBinary(), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	st := state.Empty()
	st.SetInstalled("node-22", "22", "node", "")
	st.SetInstalled("node-24", "24", "node", "")
	st.SetInstalled("broken", "1.0", "", "")
	if err := st.SetProviderCommands("node", "node-22", []string{"node"}); err != nil {
		t.Fatal(err)
	}
	st.SetGlobalCommand("tsc", "node")
	if err := st.Save(p.StateFile()); err != nil {
		t.Fatal(err)
	}
	if err := shim.Install(p.Bin(), []string{"node", "tsc"}, p.BunnyBinary()); err != nil {
		t.Fatal(err)
	}
	cat := reportCatalog{manifests: map[string]*manifest.Manifest{
		"node-22": {ID: "node-22", Name: "Node 22", Version: "22", Provides: "node", Bin: []manifest.Binary{{Name: "node"}}},
		"node-24": {ID: "node-24", Name: "Node 24", Version: "24", Provides: "node", Bin: []manifest.Binary{{Name: "node"}, {Name: "tsc"}}},
	}}
	a := &App{Paths: p, State: st, Catalog: cat}
	if err := (&UseCmd{ID: "node-24"}).Run(a); err == nil {
		t.Fatal("switch should fail while reshimming the broken package")
	}
	if _, err := os.Lstat(p.Shim("tsc")); err != nil {
		t.Fatalf("rollback deleted the pre-existing global shim: %v", err)
	}
	if owner := a.State.GlobalCommands["tsc"]; owner != "node" {
		t.Errorf("restored state lost the global shim owner: %q", owner)
	}
}
